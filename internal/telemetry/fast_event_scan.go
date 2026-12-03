package telemetry

import (
	"bytes"
	"strings"

	"github.com/buger/jsonparser"
)

func decodeJSONParserInt64(raw []byte, dt jsonparser.ValueType, dst *int64) bool {
	switch dt {
	case jsonparser.Null:
		*dst = 0
		return true
	case jsonparser.Number:
		v, err := jsonparser.ParseInt(raw)
		if err != nil {
			return false
		}
		*dst = v
		return true
	default:
		return false
	}
}

func decodeJSONParserInt(raw []byte, dt jsonparser.ValueType, dst *int) bool {
	var v int64
	if !decodeJSONParserInt64(raw, dt, &v) {
		return false
	}
	*dst = int(v)
	return true
}

func decodeJSONParserBool(raw []byte, dt jsonparser.ValueType, dst *bool) bool {
	switch dt {
	case jsonparser.Null:
		*dst = false
		return true
	case jsonparser.Boolean:
		v, err := jsonparser.ParseBoolean(raw)
		if err != nil {
			return false
		}
		*dst = v
		return true
	default:
		return false
	}
}

func decodeJSONParserString(raw []byte, dt jsonparser.ValueType, scratch *[]byte, dst *string) bool {
	switch dt {
	case jsonparser.String:
		if len(raw) == 0 {
			*dst = ""
			return true
		}
		if bytes.IndexByte(raw, '\\') < 0 {
			*dst = string(raw)
			return true
		}
		unescaped, err := jsonparser.Unescape(raw, (*scratch)[:0])
		if err != nil {
			return false
		}
		*scratch = unescaped
		*dst = string(unescaped)
		return true
	case jsonparser.Null:
		*dst = ""
		return true
	default:
		return false
	}
}

func decodeJSONParserStringSlice(raw []byte, dt jsonparser.ValueType, scratch *[]byte, dst *[]string) bool {
	if dt == jsonparser.Null {
		*dst = nil
		return true
	}
	if dt != jsonparser.Array {
		return false
	}
	var out []string
	parseOK := true
	_, err := jsonparser.ArrayEach(raw, func(elem []byte, elemType jsonparser.ValueType, _ int, elemErr error) {
		if !parseOK {
			return
		}
		if elemErr != nil {
			parseOK = false
			return
		}
		var s string
		if !decodeJSONParserString(elem, elemType, scratch, &s) {
			parseOK = false
			return
		}
		out = append(out, s)
	})
	if err != nil || !parseOK {
		return false
	}
	*dst = out
	return true
}

// unmarshalEventOverviewFast decodes a flat EventRecord JSON document into
// eventOverviewDoc using github.com/buger/jsonparser (matching gomap/TreeDB's
// hot-path JSON parser), skipping large preview/argument fields (args_sanitized,
// response_preview, query_preview, user_agent) without reflection or double-pass
// validation.
func unmarshalEventOverviewFast(data []byte, out *eventOverviewDoc) bool {
	*out = eventOverviewDoc{}
	var scratch []byte
	parseOK := true
	err := jsonparser.ObjectEach(data, func(key, value []byte, dataType jsonparser.ValueType, _ int) error {
		if !parseOK {
			return nil
		}
		switch string(key) {
		case "id":
			parseOK = decodeJSONParserString(value, dataType, &scratch, &out.ID)
		case "tool":
			parseOK = decodeJSONParserString(value, dataType, &scratch, &out.Tool)
		case "repo":
			parseOK = decodeJSONParserString(value, dataType, &scratch, &out.Repo)
		case "repos":
			parseOK = decodeJSONParserStringSlice(value, dataType, &scratch, &out.Repos)
		case "agent_id":
			parseOK = decodeJSONParserString(value, dataType, &scratch, &out.AgentID)
		case "session_id":
			parseOK = decodeJSONParserString(value, dataType, &scratch, &out.SessionID)
		case "client_name":
			parseOK = decodeJSONParserString(value, dataType, &scratch, &out.ClientName)
		case "client_version":
			parseOK = decodeJSONParserString(value, dataType, &scratch, &out.ClientVersion)
		case "harness":
			parseOK = decodeJSONParserString(value, dataType, &scratch, &out.Harness)
		case "model":
			parseOK = decodeJSONParserString(value, dataType, &scratch, &out.Model)
		case "est_req_tokens":
			parseOK = decodeJSONParserInt(value, dataType, &out.EstReqTokens)
		case "est_resp_tokens":
			parseOK = decodeJSONParserInt(value, dataType, &out.EstRespTokens)
		case "latency_ms":
			parseOK = decodeJSONParserInt64(value, dataType, &out.LatencyMs)
		case "zero_hits":
			parseOK = decodeJSONParserBool(value, dataType, &out.ZeroHits)
		case "fallback_note":
			parseOK = decodeJSONParserString(value, dataType, &scratch, &out.FallbackNote)
		case "is_error":
			parseOK = decodeJSONParserBool(value, dataType, &out.IsError)
		case "error_type":
			parseOK = decodeJSONParserString(value, dataType, &scratch, &out.ErrorType)
		case "error_msg":
			parseOK = decodeJSONParserString(value, dataType, &scratch, &out.ErrorMsg)
		case "created_at":
			parseOK = decodeJSONParserInt64(value, dataType, &out.CreatedAt)
		case "created_at_iso":
			parseOK = decodeJSONParserString(value, dataType, &scratch, &out.CreatedAtISO)
		}
		return nil
	})
	if err != nil || !parseOK {
		*out = eventOverviewDoc{}
		return false
	}
	return true
}

// unmarshalEventSessionFast decodes a flat EventRecord JSON document into
// eventSessionDoc using github.com/buger/jsonparser, skipping large preview fields.
func unmarshalEventSessionFast(data []byte, out *eventSessionDoc) bool {
	*out = eventSessionDoc{}
	var scratch []byte
	parseOK := true
	err := jsonparser.ObjectEach(data, func(key, value []byte, dataType jsonparser.ValueType, _ int) error {
		if !parseOK {
			return nil
		}
		switch string(key) {
		case "id":
			parseOK = decodeJSONParserString(value, dataType, &scratch, &out.ID)
		case "tool":
			parseOK = decodeJSONParserString(value, dataType, &scratch, &out.Tool)
		case "repo":
			parseOK = decodeJSONParserString(value, dataType, &scratch, &out.Repo)
		case "repos":
			parseOK = decodeJSONParserStringSlice(value, dataType, &scratch, &out.Repos)
		case "agent_id":
			parseOK = decodeJSONParserString(value, dataType, &scratch, &out.AgentID)
		case "session_id":
			parseOK = decodeJSONParserString(value, dataType, &scratch, &out.SessionID)
		case "transport_session_id":
			parseOK = decodeJSONParserString(value, dataType, &scratch, &out.TransportSessionID)
		case "host":
			parseOK = decodeJSONParserString(value, dataType, &scratch, &out.Host)
		case "client_name":
			parseOK = decodeJSONParserString(value, dataType, &scratch, &out.ClientName)
		case "client_version":
			parseOK = decodeJSONParserString(value, dataType, &scratch, &out.ClientVersion)
		case "harness":
			parseOK = decodeJSONParserString(value, dataType, &scratch, &out.Harness)
		case "model":
			parseOK = decodeJSONParserString(value, dataType, &scratch, &out.Model)
		case "est_req_tokens":
			parseOK = decodeJSONParserInt(value, dataType, &out.EstReqTokens)
		case "est_resp_tokens":
			parseOK = decodeJSONParserInt(value, dataType, &out.EstRespTokens)
		case "latency_ms":
			parseOK = decodeJSONParserInt64(value, dataType, &out.LatencyMs)
		case "zero_hits":
			parseOK = decodeJSONParserBool(value, dataType, &out.ZeroHits)
		case "is_error":
			parseOK = decodeJSONParserBool(value, dataType, &out.IsError)
		case "created_at":
			parseOK = decodeJSONParserInt64(value, dataType, &out.CreatedAt)
		case "created_at_iso":
			parseOK = decodeJSONParserString(value, dataType, &scratch, &out.CreatedAtISO)
		}
		return nil
	})
	if err != nil || !parseOK {
		*out = eventSessionDoc{}
		return false
	}
	return true
}

type eventSessionTouchDoc struct {
	AgentID      string   `json:"agent_id,omitempty"`
	SessionID    string   `json:"session_id,omitempty"`
	Repo         string   `json:"repo,omitempty"`
	Repos        []string `json:"repos,omitempty"`
	CreatedAt    int64    `json:"created_at"`
	CreatedAtISO string   `json:"created_at_iso"`
}

func unmarshalEventTouchFast(data []byte, out *eventSessionTouchDoc) bool {
	*out = eventSessionTouchDoc{}
	var scratch []byte
	parseOK := true
	err := jsonparser.ObjectEach(data, func(key, value []byte, dataType jsonparser.ValueType, _ int) error {
		if !parseOK {
			return nil
		}
		switch string(key) {
		case "agent_id":
			parseOK = decodeJSONParserString(value, dataType, &scratch, &out.AgentID)
		case "session_id":
			parseOK = decodeJSONParserString(value, dataType, &scratch, &out.SessionID)
		case "repo":
			parseOK = decodeJSONParserString(value, dataType, &scratch, &out.Repo)
		case "repos":
			parseOK = decodeJSONParserStringSlice(value, dataType, &scratch, &out.Repos)
		case "created_at":
			parseOK = decodeJSONParserInt64(value, dataType, &out.CreatedAt)
		case "created_at_iso":
			parseOK = decodeJSONParserString(value, dataType, &scratch, &out.CreatedAtISO)
		}
		return nil
	})
	if err != nil || !parseOK {
		*out = eventSessionTouchDoc{}
		return false
	}
	return true
}

func bytesMatchAnyRepoLower(raw []byte, wantLowerKeys []string) bool {
	if len(raw) == 0 {
		return false
	}
	for _, want := range wantLowerKeys {
		if len(raw) != len(want) {
			continue
		}
		match := true
		for i := 0; i < len(raw); i++ {
			b := raw[i]
			if b >= 'A' && b <= 'Z' {
				b += 'a' - 'A'
			}
			if b != want[i] {
				match = false
				break
			}
		}
		if match {
			return true
		}
	}
	return false
}

func stringMatchesAnyRepoLower(s string, wantLowerKeys []string) bool {
	low := strings.ToLower(strings.TrimSpace(s))
	if low == "" {
		return false
	}
	for _, want := range wantLowerKeys {
		if low == want {
			return true
		}
	}
	return false
}

// applyEventTouchZeroAlloc updates sessions[agentID::sessionID] directly from
// raw JSON bytes using jsonparser with zero string allocations in the common
// unescaped case (allocating CreatedAtISO only when an event advances LastSeenAt).
func applyEventTouchZeroAlloc(data []byte, cutWindow int64, wantRepoLower string, sessions map[string]*AgentSessionSummary, keyBuf *[]byte) {
	if wantRepoLower == "" {
		applyEventTouchZeroAllocKeys(data, cutWindow, nil, sessions, keyBuf)
		return
	}
	keys := [1]string{wantRepoLower}
	applyEventTouchZeroAllocKeys(data, cutWindow, keys[:], sessions, keyBuf)
}

// applyEventTouchZeroAllocKeys is the multi-alias version of applyEventTouchZeroAlloc
// supporting canonical + legacy alias repo matching with zero allocations in the fast path.
func applyEventTouchZeroAllocKeys(data []byte, cutWindow int64, wantRepoKeys []string, sessions map[string]*AgentSessionSummary, keyBuf *[]byte) {
	var agentRaw, sessRaw, repoRaw, reposRaw, isoRaw []byte
	var createdAt int64
	hasRepos := false
	needFallback := false
	filterRepo := len(wantRepoKeys) > 0

	err := jsonparser.ObjectEach(data, func(key, value []byte, dataType jsonparser.ValueType, _ int) error {
		switch string(key) {
		case "agent_id":
			if dataType == jsonparser.String {
				if bytes.IndexByte(value, '\\') >= 0 {
					needFallback = true
				}
				agentRaw = value
			}
		case "session_id":
			if dataType == jsonparser.String {
				if bytes.IndexByte(value, '\\') >= 0 {
					needFallback = true
				}
				sessRaw = value
			}
		case "repo":
			if filterRepo && dataType == jsonparser.String {
				if bytes.IndexByte(value, '\\') >= 0 {
					needFallback = true
				}
				repoRaw = value
			}
		case "repos":
			if filterRepo && dataType == jsonparser.Array {
				hasRepos = true
				reposRaw = value
			}
		case "created_at":
			if v, pErr := jsonparser.ParseInt(value); pErr == nil {
				createdAt = v
			} else {
				needFallback = true
			}
		case "created_at_iso":
			if dataType == jsonparser.String {
				isoRaw = value
			}
		}
		return nil
	})
	if err != nil || needFallback {
		var e eventSessionTouchDoc
		if !unmarshalEventTouchFast(data, &e) {
			return
		}
		if e.AgentID == "" || e.SessionID == "" || (cutWindow > 0 && e.CreatedAt < cutWindow) {
			return
		}
		if filterRepo {
			matched := stringMatchesAnyRepoLower(e.Repo, wantRepoKeys)
			if !matched {
				for _, r := range e.Repos {
					if stringMatchesAnyRepoLower(r, wantRepoKeys) {
						matched = true
						break
					}
				}
			}
			if !matched {
				return
			}
		}
		if s, ok := sessions[e.AgentID+"::"+e.SessionID]; ok {
			s.MCPCallCount++
			if e.CreatedAt > s.LastSeenAt {
				s.LastSeenAt = e.CreatedAt
				s.LastSeenISO = e.CreatedAtISO
			}
		}
		return
	}

	if len(agentRaw) == 0 || len(sessRaw) == 0 || (cutWindow > 0 && createdAt < cutWindow) {
		return
	}
	if filterRepo {
		matched := bytesMatchAnyRepoLower(repoRaw, wantRepoKeys)
		if !matched && hasRepos {
			_, _ = jsonparser.ArrayEach(reposRaw, func(elem []byte, dt jsonparser.ValueType, _ int, _ error) {
				if !matched && dt == jsonparser.String && bytesMatchAnyRepoLower(elem, wantRepoKeys) {
					matched = true
				}
			})
		}
		if !matched {
			return
		}
	}

	buf := (*keyBuf)[:0]
	buf = append(buf, agentRaw...)
	buf = append(buf, ':', ':')
	buf = append(buf, sessRaw...)
	*keyBuf = buf
	if s, ok := sessions[string(buf)]; ok {
		s.MCPCallCount++
		if createdAt > s.LastSeenAt {
			s.LastSeenAt = createdAt
			s.LastSeenISO = string(isoRaw)
		}
	}
}

type eventRepoOnlyDoc struct {
	Repo  string   `json:"repo,omitempty"`
	Repos []string `json:"repos,omitempty"`
}

func unmarshalEventRepoOnlyFast(data []byte, out *eventRepoOnlyDoc) bool {
	*out = eventRepoOnlyDoc{}
	var scratch []byte
	parseOK := true
	err := jsonparser.ObjectEach(data, func(key, value []byte, dataType jsonparser.ValueType, _ int) error {
		if !parseOK {
			return nil
		}
		switch string(key) {
		case "repo":
			parseOK = decodeJSONParserString(value, dataType, &scratch, &out.Repo)
		case "repos":
			parseOK = decodeJSONParserStringSlice(value, dataType, &scratch, &out.Repos)
		}
		return nil
	})
	if err != nil || !parseOK {
		*out = eventRepoOnlyDoc{}
		return false
	}
	return true
}
