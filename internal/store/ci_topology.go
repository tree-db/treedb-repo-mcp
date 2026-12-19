package store

import (
	"errors"

	"github.com/buger/jsonparser"

	"github.com/tree-db/treedb-repo-mcp/internal/doccodec"
	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
)

const (
	// CITopologyStateKey is the dedicated metadata key inside ColSyncState that
	// stores the compact static CI-topology map for review_context.
	CITopologyStateKey = "ci_topology"

	// CITopologySchemaVersion versions the persisted CITopologySummary payload.
	CITopologySchemaVersion = 1
)

// CIWorkflowSummary summarizes one GitHub Actions workflow file for review_context.
type CIWorkflowSummary struct {
	WorkflowPath        string   `json:"workflow_path"`
	Name                string   `json:"name,omitempty"`
	Triggers            []string `json:"triggers,omitempty"`
	PRGated             bool     `json:"pr_gated"`
	NightlyOrManualOnly bool     `json:"nightly_or_manual_only"`
	Commands            []string `json:"commands,omitempty"`
	ParseNote           string   `json:"parse_note,omitempty"`
}

// CITopologySummary is the cached static CI-topology map persisted natively in
// TreeDB ColSyncState under CITopologyStateKey (zero sidecar files or caches).
type CITopologySummary struct {
	SchemaVersion       int                 `json:"schema_version,omitempty"`
	Workflows           []CIWorkflowSummary `json:"workflows,omitempty"`
	UpdatedAtUnix       int64               `json:"updated_at_unix,omitempty"`
	Warnings            []string            `json:"warnings,omitempty"`
	WorkflowFingerprint string              `json:"workflow_fingerprint,omitempty"`
}

// IsEmpty reports whether summary contains no workflow entries or warnings.
func (c *CITopologySummary) IsEmpty() bool {
	return c == nil || (len(c.Workflows) == 0 && len(c.Warnings) == 0)
}

// GetCITopology loads the persisted CITopologySummary directly from TreeDB
// ColSyncState via a single point lookup.
func (s *Store) GetCITopology() (*CITopologySummary, bool, error) {
	if s == nil || s.SyncState == nil {
		return nil, false, nil
	}
	s.syncStateMu.RLock()
	raw, err := doccodec.GetJSON(s.SyncState, []byte(CITopologyStateKey))
	s.syncStateMu.RUnlock()
	if err != nil {
		return nil, false, err
	}
	if len(raw) == 0 {
		return nil, false, nil
	}
	var summary CITopologySummary
	if err := DecodeCITopologySummary(raw, &summary); err != nil {
		return nil, false, err
	}
	return &summary, true, nil
}

// PutCITopology persists summary natively in TreeDB ColSyncState under
// CITopologyStateKey.
func (s *Store) PutCITopology(summary CITopologySummary) error {
	if s == nil || s.SyncState == nil {
		return errors.New("store: sync_state collection unavailable")
	}
	if s.readOnly {
		return errors.New("store: cannot write ci_topology on read-only store")
	}
	summary.SchemaVersion = CITopologySchemaVersion
	raw, err := jsoncodec.Marshal(summary)
	if err != nil {
		return err
	}
	s.syncStateMu.Lock()
	defer s.syncStateMu.Unlock()
	s.syncStateGen++
	_, err = doccodec.UpsertJSON(s.SyncState, []byte(CITopologyStateKey), raw)
	return err
}

// DeleteCITopology removes the persisted CITopologySummary record from TreeDB
// ColSyncState. It is a no-op if the key is absent.
func (s *Store) DeleteCITopology() error {
	if s == nil || s.SyncState == nil {
		return nil
	}
	if s.readOnly {
		return errors.New("store: cannot delete ci_topology on read-only store")
	}
	s.syncStateMu.Lock()
	defer s.syncStateMu.Unlock()
	s.syncStateGen++
	_, err := s.SyncState.DeleteBatch([][]byte{[]byte(CITopologyStateKey)})
	return err
}

// DecodeCITopologySummary decodes a CITopologySummary JSON document using
// buger/jsonparser via internal/jsoncodec.
func DecodeCITopologySummary(raw []byte, out *CITopologySummary) error {
	var scratch []byte
	return jsoncodec.DecodeObject(raw, func(key, val []byte, dt jsonparser.ValueType) error {
		var err error
		switch string(key) {
		case "schema_version":
			out.SchemaVersion, err = jsoncodec.Int(val, dt)
		case "updated_at_unix":
			out.UpdatedAtUnix, err = jsoncodec.Int64(val, dt)
		case "warnings":
			out.Warnings, err = jsoncodec.StringSlice(val, dt, &scratch)
		case "workflow_fingerprint":
			out.WorkflowFingerprint, err = jsoncodec.String(val, dt, &scratch)
		case "workflows":
			if dt == jsonparser.Null {
				out.Workflows = nil
				return nil
			}
			workflows := make([]CIWorkflowSummary, 0)
			err = jsoncodec.DecodeArray(val, func(elem []byte, elemType jsonparser.ValueType) error {
				if elemType != jsonparser.Object {
					return nil
				}
				var wf CIWorkflowSummary
				if decErr := decodeCIWorkflowSummary(elem, &wf, &scratch); decErr != nil {
					return decErr
				}
				workflows = append(workflows, wf)
				return nil
			})
			if err == nil {
				out.Workflows = workflows
			}
		}
		return err
	})
}

func decodeCIWorkflowSummary(raw []byte, out *CIWorkflowSummary, scratch *[]byte) error {
	return jsoncodec.DecodeObject(raw, func(key, val []byte, dt jsonparser.ValueType) error {
		var err error
		switch string(key) {
		case "workflow_path":
			out.WorkflowPath, err = jsoncodec.String(val, dt, scratch)
		case "name":
			out.Name, err = jsoncodec.String(val, dt, scratch)
		case "triggers":
			out.Triggers, err = jsoncodec.StringSlice(val, dt, scratch)
		case "pr_gated":
			out.PRGated, err = jsoncodec.Bool(val, dt)
		case "nightly_or_manual_only":
			out.NightlyOrManualOnly, err = jsoncodec.Bool(val, dt)
		case "commands":
			out.Commands, err = jsoncodec.StringSlice(val, dt, scratch)
		case "parse_note":
			out.ParseNote, err = jsoncodec.String(val, dt, scratch)
		}
		return err
	})
}
