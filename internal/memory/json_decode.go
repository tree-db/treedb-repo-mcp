package memory

import (
	"fmt"
	"strings"

	"github.com/buger/jsonparser"

	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
)

// DecodeMemoryRecord decodes a MemoryRecord JSON document using buger/jsonparser.
func DecodeMemoryRecord(data []byte, rec *MemoryRecord) error {
	*rec = MemoryRecord{}
	var scratch []byte
	return jsoncodec.DecodeObject(data, func(key, val []byte, dt jsonparser.ValueType) error {
		var err error
		switch string(key) {
		case "id":
			rec.ID, err = jsoncodec.String(val, dt, &scratch)
		case "namespace":
			rec.Namespace, err = jsoncodec.String(val, dt, &scratch)
		case "kind":
			rec.Kind, err = jsoncodec.String(val, dt, &scratch)
		case "invariant_class":
			rec.InvariantClass, err = jsoncodec.String(val, dt, &scratch)
		case "tier":
			rec.Tier, err = jsoncodec.String(val, dt, &scratch)
		case "verification_status":
			rec.VerificationStatus, err = jsoncodec.String(val, dt, &scratch)
		case "confidence":
			rec.Confidence, err = jsoncodec.Float64(val, dt)
		case "title":
			rec.Title, err = jsoncodec.String(val, dt, &scratch)
		case "body":
			rec.Body, err = jsoncodec.String(val, dt, &scratch)
		case "observations":
			rec.Observations, err = jsoncodec.StringSlice(val, dt, &scratch)
		case "tags":
			rec.Tags, err = jsoncodec.StringSlice(val, dt, &scratch)
		case "tags_text":
			rec.TagsText, err = jsoncodec.String(val, dt, &scratch)
		case "linked_paths":
			rec.LinkedPaths, err = jsoncodec.StringSlice(val, dt, &scratch)
		case "linked_path_anchors":
			rec.LinkedPathAnchors, err = jsoncodec.StringSlice(val, dt, &scratch)
		case "linked_symbols":
			rec.LinkedSymbols, err = jsoncodec.StringSlice(val, dt, &scratch)
		case "entities":
			rec.Entities, err = jsoncodec.StringSlice(val, dt, &scratch)
		case "linked_text":
			rec.LinkedText, err = jsoncodec.String(val, dt, &scratch)
		case "linked_commit_sha":
			rec.LinkedCommitSHA, err = jsoncodec.String(val, dt, &scratch)
		case "linked_file_hashes":
			rec.LinkedFileHashes, err = jsoncodec.StringMap(val, dt)
		case "source_turn_id":
			rec.SourceTurnID, err = jsoncodec.String(val, dt, &scratch)
		case "source_agent_id":
			rec.SourceAgentID, err = jsoncodec.String(val, dt, &scratch)
		case "version":
			rec.Version, err = jsoncodec.Int(val, dt)
		case "supersedes_id":
			rec.SupersedesID, err = jsoncodec.String(val, dt, &scratch)
		case "superseded_by":
			rec.SupersededBy, err = jsoncodec.String(val, dt, &scratch)
		case "invalidated_reason":
			rec.InvalidatedReason, err = jsoncodec.String(val, dt, &scratch)
		case "active":
			rec.Active, err = jsoncodec.Bool(val, dt)
		case "valid_from":
			rec.ValidFrom, err = jsoncodec.Int64(val, dt)
		case "valid_until":
			rec.ValidUntil, err = jsoncodec.Int64(val, dt)
		case "created_at":
			rec.CreatedAt, err = jsoncodec.Int64(val, dt)
		case "updated_at":
			rec.UpdatedAt, err = jsoncodec.Int64(val, dt)
		case "expires_at":
			rec.ExpiresAt, err = jsoncodec.Int64(val, dt)
		case "access_count":
			rec.AccessCount, err = jsoncodec.Int64(val, dt)
		case "last_accessed_at":
			rec.LastAccessedAt, err = jsoncodec.Int64(val, dt)
		}
		return err
	})
}

// DecodeEdgeRecord decodes an EdgeRecord JSON document using buger/jsonparser.
func DecodeEdgeRecord(data []byte, rec *EdgeRecord) error {
	*rec = EdgeRecord{}
	var scratch []byte
	return jsoncodec.DecodeObject(data, func(key, val []byte, dt jsonparser.ValueType) error {
		var err error
		switch string(key) {
		case "id":
			rec.ID, err = jsoncodec.String(val, dt, &scratch)
		case "src_entity":
			rec.SrcEntity, err = jsoncodec.String(val, dt, &scratch)
		case "src_label":
			rec.SrcLabel, err = jsoncodec.String(val, dt, &scratch)
		case "relation":
			rec.Relation, err = jsoncodec.String(val, dt, &scratch)
		case "dst_entity":
			rec.DstEntity, err = jsoncodec.String(val, dt, &scratch)
		case "dst_label":
			rec.DstLabel, err = jsoncodec.String(val, dt, &scratch)
		case "memory_id":
			rec.MemoryID, err = jsoncodec.String(val, dt, &scratch)
		case "namespace":
			rec.Namespace, err = jsoncodec.String(val, dt, &scratch)
		case "confidence":
			rec.Confidence, err = jsoncodec.Float64(val, dt)
		case "active":
			rec.Active, err = jsoncodec.Bool(val, dt)
		case "valid_from":
			rec.ValidFrom, err = jsoncodec.Int64(val, dt)
		case "valid_until":
			rec.ValidUntil, err = jsoncodec.Int64(val, dt)
		case "created_at":
			rec.CreatedAt, err = jsoncodec.Int64(val, dt)
		case "updated_at":
			rec.UpdatedAt, err = jsoncodec.Int64(val, dt)
		}
		return err
	})
}

func decodeRelationInput(data []byte, out *RelationInput, scratch *[]byte) error {
	return jsoncodec.DecodeObject(data, func(key, val []byte, dt jsonparser.ValueType) error {
		var err error
		switch string(key) {
		case "src":
			out.Src, err = jsoncodec.String(val, dt, scratch)
		case "relation":
			out.Relation, err = jsoncodec.String(val, dt, scratch)
		case "dst":
			out.Dst, err = jsoncodec.String(val, dt, scratch)
		case "confidence":
			out.Confidence, err = jsoncodec.Float64Ptr(val, dt)
		case "valid_from":
			out.ValidFrom, err = jsoncodec.String(val, dt, scratch)
		case "valid_until":
			out.ValidUntil, err = jsoncodec.String(val, dt, scratch)
		}
		return err
	})
}

// DecodeRetainInput decodes a RetainInput JSON payload strictly.
func DecodeRetainInput(data []byte, out *RetainInput) error {
	*out = RetainInput{}
	var scratch []byte
	var contentAlias string
	if err := jsoncodec.DecodeObjectStrict(data, func(key, val []byte, dt jsonparser.ValueType) error {
		var err error
		switch string(key) {
		case "namespace":
			out.Namespace, err = jsoncodec.String(val, dt, &scratch)
		case "kind":
			out.Kind, err = jsoncodec.String(val, dt, &scratch)
		case "invariant_class":
			out.InvariantClass, err = jsoncodec.String(val, dt, &scratch)
		case "tier":
			out.Tier, err = jsoncodec.String(val, dt, &scratch)
		case "verification_status":
			out.VerificationStatus, err = jsoncodec.String(val, dt, &scratch)
		case "confidence":
			out.Confidence, err = jsoncodec.Float64Ptr(val, dt)
		case "title":
			out.Title, err = jsoncodec.String(val, dt, &scratch)
		case "body":
			out.Body, err = jsoncodec.String(val, dt, &scratch)
		case "content":
			contentAlias, err = jsoncodec.String(val, dt, &scratch)
		case "tags":
			out.Tags, err = jsoncodec.StringSlice(val, dt, &scratch)
		case "linked_paths":
			out.LinkedPaths, err = jsoncodec.StringSlice(val, dt, &scratch)
		case "linked_symbols":
			out.LinkedSymbols, err = jsoncodec.StringSlice(val, dt, &scratch)
		case "entities":
			out.Entities, err = jsoncodec.StringSlice(val, dt, &scratch)
		case "relations":
			if dt == jsonparser.Null {
				out.Relations = nil
			} else if dt != jsonparser.Array {
				err = fmt.Errorf("expected relations array, got %s", dt)
			} else {
				err = jsoncodec.DecodeArray(val, func(elem []byte, elemType jsonparser.ValueType) error {
					if elemType != jsonparser.Object {
						return fmt.Errorf("expected relation object, got %s", elemType)
					}
					var rel RelationInput
					if rErr := decodeRelationInput(elem, &rel, &scratch); rErr != nil {
						return rErr
					}
					out.Relations = append(out.Relations, rel)
					return nil
				})
			}
		case "linked_commit_sha":
			out.LinkedCommitSHA, err = jsoncodec.String(val, dt, &scratch)
		case "linked_file_hashes":
			out.LinkedFileHashes, err = jsoncodec.StringMap(val, dt)
		case "source_turn_id":
			out.SourceTurnID, err = jsoncodec.String(val, dt, &scratch)
		case "source_agent_id":
			out.SourceAgentID, err = jsoncodec.String(val, dt, &scratch)
		case "valid_from":
			out.ValidFrom, err = jsoncodec.String(val, dt, &scratch)
		case "valid_until":
			out.ValidUntil, err = jsoncodec.String(val, dt, &scratch)
		case "supersedes_id":
			out.SupersedesID, err = jsoncodec.String(val, dt, &scratch)
		case "ttl_seconds":
			out.TTLSeconds, err = jsoncodec.Int64(val, dt)
		case "dedupe_mode":
			out.DedupeMode, err = jsoncodec.String(val, dt, &scratch)
		}
		return err
	}); err != nil {
		return err
	}
	if strings.TrimSpace(out.Body) == "" && strings.TrimSpace(contentAlias) != "" {
		out.Body = contentAlias
	}
	return nil
}

// DecodeRecallOptions decodes RecallOptions JSON payload strictly.
func DecodeRecallOptions(data []byte, out *RecallOptions) error {
	*out = RecallOptions{}
	var scratch []byte
	return jsoncodec.DecodeObjectStrict(data, func(key, val []byte, dt jsonparser.ValueType) error {
		var err error
		switch string(key) {
		case "query":
			out.Query, err = jsoncodec.String(val, dt, &scratch)
		case "mode":
			out.Mode, err = jsoncodec.String(val, dt, &scratch)
		case "namespace":
			out.Namespace, err = jsoncodec.String(val, dt, &scratch)
		case "kind":
			out.Kind, err = jsoncodec.String(val, dt, &scratch)
		case "tier":
			out.Tier, err = jsoncodec.String(val, dt, &scratch)
		case "verification_status":
			out.VerificationStatus, err = jsoncodec.String(val, dt, &scratch)
		case "tag":
			out.Tag, err = jsoncodec.String(val, dt, &scratch)
		case "linked_path":
			out.LinkedPath, err = jsoncodec.String(val, dt, &scratch)
		case "linked_paths":
			out.LinkedPaths, err = jsoncodec.StringSlice(val, dt, &scratch)
		case "ref":
			out.Ref, err = jsoncodec.String(val, dt, &scratch)
		case "as_of":
			out.AsOf, err = jsoncodec.String(val, dt, &scratch)
		case "min_confidence":
			out.MinConfidence, err = jsoncodec.Float64(val, dt)
		case "include_inactive":
			out.IncludeInactive, err = jsoncodec.Bool(val, dt)
		case "include_expired":
			out.IncludeExpired, err = jsoncodec.Bool(val, dt)
		case "exclude_handoffs":
			out.ExcludeHandoffs, err = jsoncodec.Bool(val, dt)
		case "exclude_injection_flagged":
			out.ExcludeInjectionFlagged, err = jsoncodec.Bool(val, dt)
		case "graph_hops":
			out.GraphHops, err = jsoncodec.Int(val, dt)
		case "top_k":
			out.TopK, err = jsoncodec.Int(val, dt)
		}
		return err
	})
}

// DecodeInvalidateInput decodes InvalidateInput JSON payload strictly.
func DecodeInvalidateInput(data []byte, out *InvalidateInput) error {
	*out = InvalidateInput{}
	var scratch []byte
	return jsoncodec.DecodeObjectStrict(data, func(key, val []byte, dt jsonparser.ValueType) error {
		var err error
		switch string(key) {
		case "id":
			out.ID, err = jsoncodec.String(val, dt, &scratch)
		case "reason":
			out.Reason, err = jsoncodec.String(val, dt, &scratch)
		case "superseded_by":
			out.SupersededBy, err = jsoncodec.String(val, dt, &scratch)
		}
		return err
	})
}

// DecodeLinkInput decodes LinkInput JSON payload strictly.
func DecodeLinkInput(data []byte, out *LinkInput) error {
	*out = LinkInput{}
	var scratch []byte
	return jsoncodec.DecodeObjectStrict(data, func(key, val []byte, dt jsonparser.ValueType) error {
		var err error
		switch string(key) {
		case "namespace":
			out.Namespace, err = jsoncodec.String(val, dt, &scratch)
		case "src":
			out.Src, err = jsoncodec.String(val, dt, &scratch)
		case "relation":
			out.Relation, err = jsoncodec.String(val, dt, &scratch)
		case "dst":
			out.Dst, err = jsoncodec.String(val, dt, &scratch)
		case "memory_id":
			out.MemoryID, err = jsoncodec.String(val, dt, &scratch)
		case "confidence":
			out.Confidence, err = jsoncodec.Float64Ptr(val, dt)
		case "valid_from":
			out.ValidFrom, err = jsoncodec.String(val, dt, &scratch)
		case "valid_until":
			out.ValidUntil, err = jsoncodec.String(val, dt, &scratch)
		}
		return err
	})
}

// DecodeGraphQueryOptions decodes GraphQueryOptions JSON payload strictly.
func DecodeGraphQueryOptions(data []byte, out *GraphQueryOptions) error {
	*out = GraphQueryOptions{}
	var scratch []byte
	return jsoncodec.DecodeObjectStrict(data, func(key, val []byte, dt jsonparser.ValueType) error {
		var err error
		switch string(key) {
		case "entity":
			out.Entity, err = jsoncodec.String(val, dt, &scratch)
		case "relation":
			out.Relation, err = jsoncodec.String(val, dt, &scratch)
		case "namespace":
			out.Namespace, err = jsoncodec.String(val, dt, &scratch)
		case "direction":
			out.Direction, err = jsoncodec.String(val, dt, &scratch)
		case "hops":
			out.Hops, err = jsoncodec.Int(val, dt)
		case "as_of":
			out.AsOf, err = jsoncodec.String(val, dt, &scratch)
		case "include_inactive":
			out.IncludeInactive, err = jsoncodec.Bool(val, dt)
		case "include_memories":
			out.IncludeMemories, err = jsoncodec.Bool(val, dt)
		case "max_edges":
			out.MaxEdges, err = jsoncodec.Int(val, dt)
		}
		return err
	})
}

// DecodeHandoffInput decodes HandoffInput JSON payload strictly.
func DecodeHandoffInput(data []byte, out *HandoffInput) error {
	*out = HandoffInput{}
	var scratch []byte
	return jsoncodec.DecodeObjectStrict(data, func(key, val []byte, dt jsonparser.ValueType) error {
		var err error
		switch string(key) {
		case "namespace":
			out.Namespace, err = jsoncodec.String(val, dt, &scratch)
		case "branch":
			out.Branch, err = jsoncodec.String(val, dt, &scratch)
		case "task_ref":
			out.TaskRef, err = jsoncodec.String(val, dt, &scratch)
		case "summary":
			out.Summary, err = jsoncodec.String(val, dt, &scratch)
		case "completed":
			out.Completed, err = jsoncodec.StringSlice(val, dt, &scratch)
		case "blockers":
			out.Blockers, err = jsoncodec.StringSlice(val, dt, &scratch)
		case "next_steps":
			out.NextSteps, err = jsoncodec.StringSlice(val, dt, &scratch)
		case "linked_paths":
			out.LinkedPaths, err = jsoncodec.StringSlice(val, dt, &scratch)
		case "linked_symbols":
			out.LinkedSymbols, err = jsoncodec.StringSlice(val, dt, &scratch)
		case "entities":
			out.Entities, err = jsoncodec.StringSlice(val, dt, &scratch)
		case "linked_commit_sha":
			out.LinkedCommitSHA, err = jsoncodec.String(val, dt, &scratch)
		case "linked_file_hashes":
			out.LinkedFileHashes, err = jsoncodec.StringMap(val, dt)
		case "source_agent_id":
			out.SourceAgentID, err = jsoncodec.String(val, dt, &scratch)
		case "source_turn_id":
			out.SourceTurnID, err = jsoncodec.String(val, dt, &scratch)
		case "verification_status":
			out.VerificationStatus, err = jsoncodec.String(val, dt, &scratch)
		case "ttl_seconds":
			out.TTLSeconds, err = jsoncodec.Int64(val, dt)
		}
		return err
	})
}

// DecodePackOptions decodes PackOptions JSON payload strictly.
func DecodePackOptions(data []byte, out *PackOptions) error {
	*out = PackOptions{}
	var scratch []byte
	return jsoncodec.DecodeObjectStrict(data, func(key, val []byte, dt jsonparser.ValueType) error {
		var err error
		switch string(key) {
		case "query":
			out.Query, err = jsoncodec.String(val, dt, &scratch)
		case "branch":
			out.Branch, err = jsoncodec.String(val, dt, &scratch)
		case "namespace":
			out.Namespace, err = jsoncodec.String(val, dt, &scratch)
		case "changed_paths":
			out.ChangedPaths, err = jsoncodec.StringSlice(val, dt, &scratch)
		case "ref":
			out.Ref, err = jsoncodec.String(val, dt, &scratch)
		case "as_of":
			out.AsOf, err = jsoncodec.String(val, dt, &scratch)
		case "max_tokens":
			out.MaxTokens, err = jsoncodec.Int(val, dt)
		case "include_handoff":
			out.IncludeHandoff, err = jsoncodec.BoolPtr(val, dt)
		case "graph_hops":
			out.GraphHops, err = jsoncodec.IntPtr(val, dt)
		case "verification_status":
			out.VerificationStatus, err = jsoncodec.String(val, dt, &scratch)
		case "min_confidence":
			out.MinConfidence, err = jsoncodec.Float64(val, dt)
		case "exclude_injection_flagged":
			out.ExcludeInjectionFlagged, err = jsoncodec.BoolPtr(val, dt)
		}
		return err
	})
}

// DecodeConsolidateOptions decodes ConsolidateOptions JSON payload strictly.
func DecodeConsolidateOptions(data []byte, out *ConsolidateOptions) error {
	*out = ConsolidateOptions{}
	var scratch []byte
	return jsoncodec.DecodeObjectStrict(data, func(key, val []byte, dt jsonparser.ValueType) error {
		var err error
		switch string(key) {
		case "namespace":
			out.Namespace, err = jsoncodec.String(val, dt, &scratch)
		case "dry_run":
			out.DryRun, err = jsoncodec.Bool(val, dt)
		case "dedupe_threshold":
			out.DedupeThreshold, err = jsoncodec.Float64(val, dt)
		case "stale_unverified_days":
			out.StaleUnverifiedDays, err = jsoncodec.Int(val, dt)
		case "recent_turns":
			if dt == jsonparser.Null {
				out.RecentTurns = nil
			} else if dt != jsonparser.Array {
				err = fmt.Errorf("expected recent_turns array, got %s", dt)
			} else {
				err = jsoncodec.DecodeArray(val, func(elem []byte, elemType jsonparser.ValueType) error {
					if elemType != jsonparser.Object {
						return fmt.Errorf("expected turn candidate object, got %s", elemType)
					}
					var tc TurnCandidate
					if tErr := jsoncodec.DecodeObject(elem, func(k, v []byte, vdt jsonparser.ValueType) error {
						var fErr error
						switch string(k) {
						case "turn_id":
							tc.TurnID, fErr = jsoncodec.String(v, vdt, &scratch)
						case "agent_id":
							tc.AgentID, fErr = jsoncodec.String(v, vdt, &scratch)
						case "repo":
							tc.Repo, fErr = jsoncodec.String(v, vdt, &scratch)
						case "task_ref":
							tc.TaskRef, fErr = jsoncodec.String(v, vdt, &scratch)
						case "branch":
							tc.Branch, fErr = jsoncodec.String(v, vdt, &scratch)
						case "summary":
							tc.Summary, fErr = jsoncodec.String(v, vdt, &scratch)
						case "files_touched":
							tc.FilesTouched, fErr = jsoncodec.StringSlice(v, vdt, &scratch)
						case "created_at":
							tc.CreatedAt, fErr = jsoncodec.String(v, vdt, &scratch)
						}
						return fErr
					}); tErr != nil {
						return tErr
					}
					out.RecentTurns = append(out.RecentTurns, tc)
					return nil
				})
			}
		}
		return err
	})
}
