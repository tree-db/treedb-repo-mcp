package daemon

import (
	"fmt"

	"github.com/buger/jsonparser"

	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
	"github.com/tree-db/treedb-repo-mcp/internal/localembed"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

func decodeCLIQueryRequest(data []byte, req *CLIQueryRequest) error {
	*req = CLIQueryRequest{}
	var scratch []byte
	return jsoncodec.DecodeObjectStrict(data, func(key, val []byte, dt jsonparser.ValueType) error {
		var err error
		switch string(key) {
		case "target":
			req.Target, err = jsoncodec.String(val, dt, &scratch)
		case "query":
			req.Query, err = jsoncodec.String(val, dt, &scratch)
		case "ref":
			req.Ref, err = jsoncodec.String(val, dt, &scratch)
		case "mode":
			req.Mode, err = jsoncodec.String(val, dt, &scratch)
		case "vector_mode":
			req.VectorMode, err = jsoncodec.String(val, dt, &scratch)
		case "operator":
			req.Operator, err = jsoncodec.String(val, dt, &scratch)
		case "query_mode":
			req.QueryMode, err = jsoncodec.String(val, dt, &scratch)
		case "fuzzy":
			req.Fuzzy, err = jsoncodec.String(val, dt, &scratch)
		case "top_k":
			req.TopK, err = jsoncodec.Int(val, dt)
		case "top_dir":
			req.TopDir, err = jsoncodec.String(val, dt, &scratch)
		case "ext":
			req.Ext, err = jsoncodec.String(val, dt, &scratch)
		case "lang":
			req.Lang, err = jsoncodec.String(val, dt, &scratch)
		case "kind":
			req.Kind, err = jsoncodec.String(val, dt, &scratch)
		case "defs_only":
			req.DefsOnly, err = jsoncodec.Bool(val, dt)
		case "scope":
			req.Scope, err = jsoncodec.String(val, dt, &scratch)
		case "state":
			req.State, err = jsoncodec.String(val, dt, &scratch)
		case "exclude_bots":
			req.ExcludeBots, err = jsoncodec.Bool(val, dt)
		case "slop":
			req.Slop, err = jsoncodec.Int(val, dt)
		case "collection":
			req.Collection, err = jsoncodec.String(val, dt, &scratch)
		case "response_mode":
			req.ResponseMode, err = jsoncodec.String(val, dt, &scratch)
		case "max_passage_runes":
			req.MaxPassageRunes, err = jsoncodec.Int(val, dt)
		case "explain":
			req.Explain, err = jsoncodec.Bool(val, dt)
		}
		return err
	})
}

func decodeCLIErrorResponse(data []byte, out *cliErrorResponse) error {
	*out = cliErrorResponse{}
	var scratch []byte
	return jsoncodec.DecodeObject(data, func(key, val []byte, dt jsonparser.ValueType) error {
		if string(key) == "error" {
			var err error
			out.Error, err = jsoncodec.String(val, dt, &scratch)
			return err
		}
		return nil
	})
}

// DecodeRegisterRepoRequest decodes a RegisterRepoRequest JSON payload strictly.
func DecodeRegisterRepoRequest(data []byte, req *RegisterRepoRequest) error {
	*req = RegisterRepoRequest{}
	var scratch []byte
	return jsoncodec.DecodeObjectStrict(data, func(key, val []byte, dt jsonparser.ValueType) error {
		var err error
		switch string(key) {
		case "github_repo":
			req.GitHubRepo, err = jsoncodec.String(val, dt, &scratch)
		case "path":
			req.Path, err = jsoncodec.String(val, dt, &scratch)
		case "name":
			req.Name, err = jsoncodec.String(val, dt, &scratch)
		case "aliases":
			req.Aliases, err = jsoncodec.StringSlice(val, dt, &scratch)
		case "include_extensions":
			req.IncludeExtensions, err = jsoncodec.StringSlice(val, dt, &scratch)
		case "source_kind":
			req.SourceKind, err = jsoncodec.String(val, dt, &scratch)
		case "index_pdfs":
			req.IndexPDFs, err = jsoncodec.BoolPtr(val, dt)
		case "index_rich_docs":
			req.IndexRichDocs, err = jsoncodec.BoolPtr(val, dt)
		case "max_doc_bytes":
			req.MaxDocBytes, err = jsoncodec.Int64(val, dt)
		case "pdf_ocr":
			req.PDFOCR, err = jsoncodec.String(val, dt, &scratch)
		case "pdf_ocr_cmd":
			req.PDFOCRCmd, err = jsoncodec.String(val, dt, &scratch)
		case "pdf_ocr_concurrency":
			req.PDFOCRConcurrency, err = jsoncodec.Int(val, dt)
		case "pdf_ocr_max_pages":
			req.PDFOCRMaxPages, err = jsoncodec.Int(val, dt)
		case "pdf_ocr_timeout":
			req.PDFOCRTimeout, err = jsoncodec.String(val, dt, &scratch)
		case "pinned":
			req.Pinned, err = jsoncodec.Bool(val, dt)
		case "sync_github":
			req.SyncGitHub, err = jsoncodec.BoolPtr(val, dt)
		case "disable_github":
			req.DisableGitHub, err = jsoncodec.BoolPtr(val, dt)
		case "added_by":
			req.AddedBy, err = jsoncodec.String(val, dt, &scratch)
		case "wait_lexical_sec":
			req.WaitLexicalSec, err = jsoncodec.Int(val, dt)
		case "skip_snapshot_pull":
			req.SkipSnapshotPull, err = jsoncodec.Bool(val, dt)
		}
		return err
	})
}

func decodeRepoSummary(data []byte, s *RepoSummary, scratch *[]byte) error {
	*s = RepoSummary{}
	return jsoncodec.DecodeObject(data, func(key, val []byte, dt jsonparser.ValueType) error {
		var err error
		switch string(key) {
		case "name":
			s.Name, err = jsoncodec.String(val, dt, scratch)
		case "repo_dir":
			s.RepoDir, err = jsoncodec.String(val, dt, scratch)
		case "github_repo":
			s.GitHubRepo, err = jsoncodec.String(val, dt, scratch)
		case "aliases":
			s.Aliases, err = jsoncodec.StringSlice(val, dt, scratch)
		case "head_sha":
			s.HeadSHA, err = jsoncodec.String(val, dt, scratch)
		case "indexed_sha":
			s.IndexedSHA, err = jsoncodec.String(val, dt, scratch)
		case "lag_commits":
			s.LagCommits, err = jsoncodec.Int(val, dt)
		case "lag_unknown":
			s.LagUnknown, err = jsoncodec.Bool(val, dt)
		case "watcher_state":
			s.WatcherState, err = jsoncodec.String(val, dt, scratch)
		case "last_git_poll":
			s.LastGitPoll, err = jsoncodec.String(val, dt, scratch)
		case "last_repo_sync":
			s.LastRepoSync, err = jsoncodec.String(val, dt, scratch)
		case "last_gh_poll":
			s.LastGitHubPol, err = jsoncodec.String(val, dt, scratch)
		case "disk_mib":
			s.DiskMiB, err = jsoncodec.Float64(val, dt)
		case "files_indexed":
			s.FilesIndexed, err = jsoncodec.Int(val, dt)
		case "symbol_count":
			s.SymbolCount, err = jsoncodec.Int(val, dt)
		case "health":
			s.Health, err = jsoncodec.String(val, dt, scratch)
		case "health_reason":
			s.HealthReason, err = jsoncodec.String(val, dt, scratch)
		case "pinned":
			s.Pinned, err = jsoncodec.Bool(val, dt)
		case "auto_managed":
			s.AutoManaged, err = jsoncodec.Bool(val, dt)
		case "added_at":
			s.AddedAt, err = jsoncodec.String(val, dt, scratch)
		case "added_by":
			s.AddedBy, err = jsoncodec.String(val, dt, scratch)
		case "last_used_at":
			s.LastUsedAt, err = jsoncodec.String(val, dt, scratch)
		case "idle_days":
			s.IdleDays, err = jsoncodec.Float64(val, dt)
		case "queries_24h":
			s.Queries24h, err = jsoncodec.Int(val, dt)
		case "total_queries":
			s.TotalQueries, err = jsoncodec.Int64(val, dt)
		case "embedding_state":
			s.EmbeddingState, err = jsoncodec.String(val, dt, scratch)
		case "embedding_progress_pct":
			s.EmbeddingProgressPct, err = jsoncodec.Float64(val, dt)
		case "embedding_chunks_done":
			s.EmbeddingChunksDone, err = jsoncodec.Int(val, dt)
		case "embedding_chunks_total":
			s.EmbeddingChunksTotal, err = jsoncodec.Int(val, dt)
		case "embedding_error":
			s.EmbeddingError, err = jsoncodec.String(val, dt, scratch)
		case "source_kind":
			s.SourceKind, err = jsoncodec.String(val, dt, scratch)
		case "index_pdfs":
			s.IndexPDFs, err = jsoncodec.Bool(val, dt)
		case "index_rich_docs":
			s.IndexRichDocs, err = jsoncodec.Bool(val, dt)
		case "doc_outlines_count":
			s.DocOutlinesCount, err = jsoncodec.Int(val, dt)
		case "caption_anchors_count":
			s.CaptionAnchorsCount, err = jsoncodec.Int(val, dt)
		case "doc_edges_count":
			s.DocEdgesCount, err = jsoncodec.Int(val, dt)
		case "pdf_ocr_mode":
			s.PDFOCRMode, err = jsoncodec.String(val, dt, scratch)
		}
		return err
	})
}

func decodeStatusReport(data []byte, rep *StatusReport, scratch *[]byte) error {
	*rep = StatusReport{}
	return jsoncodec.DecodeObject(data, func(key, val []byte, dt jsonparser.ValueType) error {
		var err error
		switch string(key) {
		case "repo_dir":
			rep.RepoDir, err = jsoncodec.String(val, dt, scratch)
		case "github_repo":
			rep.GitHubRepo, err = jsoncodec.String(val, dt, scratch)
		case "data_dir":
			rep.DataDir, err = jsoncodec.String(val, dt, scratch)
		case "socket_path":
			rep.SocketPath, err = jsoncodec.String(val, dt, scratch)
		case "http_addr":
			rep.HTTPAddr, err = jsoncodec.String(val, dt, scratch)
		case "read_only":
			rep.ReadOnly, err = jsoncodec.Bool(val, dt)
		case "pack_tag":
			rep.PackTag, err = jsoncodec.String(val, dt, scratch)
		case "pack_source":
			rep.PackSource, err = jsoncodec.String(val, dt, scratch)
		case "source_kind":
			rep.SourceKind, err = jsoncodec.String(val, dt, scratch)
		case "index_pdfs":
			rep.IndexPDFs, err = jsoncodec.Bool(val, dt)
		case "index_rich_docs":
			rep.IndexRichDocs, err = jsoncodec.Bool(val, dt)
		case "doc_outlines_count":
			rep.DocOutlinesCount, err = jsoncodec.Int(val, dt)
		case "caption_anchors_count":
			rep.CaptionAnchorsCount, err = jsoncodec.Int(val, dt)
		case "doc_edges_count":
			rep.DocEdgesCount, err = jsoncodec.Int(val, dt)
		case "pdf_ocr_mode":
			rep.PDFOCRMode, err = jsoncodec.String(val, dt, scratch)
		case "current_head_sha":
			rep.CurrentHeadSHA, err = jsoncodec.String(val, dt, scratch)
		case "repo_sync_state":
			if dt == jsonparser.Object {
				var rec store.SyncStateRecord
				if err = store.DecodeSyncStateRecord(val, &rec); err == nil {
					rep.RepoSyncState = &rec
				}
			}
		case "github_sync_state":
			if dt == jsonparser.Object {
				var rec store.SyncStateRecord
				if err = store.DecodeSyncStateRecord(val, &rec); err == nil {
					rep.GitHubSyncState = &rec
				}
			}
		case "embedding":
			if dt == jsonparser.Object {
				err = jsoncodec.DecodeObject(val, func(k, v []byte, vdt jsonparser.ValueType) error {
					var fErr error
					switch string(k) {
					case "enabled":
						rep.Embedding.Enabled, fErr = jsoncodec.Bool(v, vdt)
					case "provider":
						rep.Embedding.Provider, fErr = jsoncodec.String(v, vdt, scratch)
					case "model":
						rep.Embedding.Model, fErr = jsoncodec.String(v, vdt, scratch)
					case "dimensions":
						rep.Embedding.Dimensions, fErr = jsoncodec.Int(v, vdt)
					}
					return fErr
				})
			}
		case "managed_embedders":
			if dt == jsonparser.Array {
				err = jsoncodec.DecodeArray(val, func(elem []byte, elemType jsonparser.ValueType) error {
					if elemType != jsonparser.Object {
						return fmt.Errorf("expected managed_embedder object, got %s", elemType)
					}
					var inst localembed.InstanceStatus
					if iErr := jsoncodec.DecodeObject(elem, func(k, v []byte, vdt jsonparser.ValueType) error {
						var fErr error
						switch string(k) {
						case "preset":
							inst.Preset, fErr = jsoncodec.String(v, vdt, scratch)
						case "model":
							inst.Model, fErr = jsoncodec.String(v, vdt, scratch)
						case "server_mode":
							inst.ServerMode, fErr = jsoncodec.String(v, vdt, scratch)
						case "backend":
							inst.Backend, fErr = jsoncodec.String(v, vdt, scratch)
						case "state":
							inst.State, fErr = jsoncodec.String(v, vdt, scratch)
						case "pid":
							inst.PID, fErr = jsoncodec.Int(v, vdt)
						case "wake_count":
							inst.WakeCount, fErr = jsoncodec.Int(v, vdt)
						case "idle_ttl":
							inst.IdleTTL, fErr = jsoncodec.String(v, vdt, scratch)
						}
						return fErr
					}); iErr != nil {
						return iErr
					}
					rep.ManagedEmbedders = append(rep.ManagedEmbedders, inst)
					return nil
				})
			}
		case "disk_usage_bytes":
			rep.DiskUsageBytes, err = jsoncodec.Int64(val, dt)
		case "collections":
			if dt == jsonparser.Array {
				err = jsoncodec.DecodeArray(val, func(elem []byte, elemType jsonparser.ValueType) error {
					if elemType != jsonparser.Object {
						return fmt.Errorf("expected collection summary object, got %s", elemType)
					}
					var cs store.IndexStorageSummary
					if cErr := jsoncodec.DecodeObject(elem, func(k, v []byte, vdt jsonparser.ValueType) error {
						var fErr error
						switch string(k) {
						case "collection":
							cs.Collection, fErr = jsoncodec.String(v, vdt, scratch)
						case "live_documents":
							cs.LiveDocuments, fErr = jsoncodec.Uint64(v, vdt)
						case "deleted_documents":
							cs.DeletedDocuments, fErr = jsoncodec.Uint64(v, vdt)
						case "posting_blocks":
							cs.PostingBlocks, fErr = jsoncodec.Uint64(v, vdt)
						case "sealed_posting_blocks":
							cs.SealedPostingBlocks, fErr = jsoncodec.Uint64(v, vdt)
						case "micro_posting_blocks":
							cs.MicroPostingBlocks, fErr = jsoncodec.Uint64(v, vdt)
						case "delta_posting_blocks":
							cs.DeltaPostingBlocks, fErr = jsoncodec.Uint64(v, vdt)
						case "stale_postings":
							cs.StalePostings, fErr = jsoncodec.Uint64(v, vdt)
						case "root_generation":
							cs.RootGeneration, fErr = jsoncodec.Uint64(v, vdt)
						}
						return fErr
					}); cErr != nil {
						return cErr
					}
					rep.Collections = append(rep.Collections, cs)
					return nil
				})
			}
		case "daemon":
			if dt == jsonparser.Object {
				var rt DaemonRuntimeStatus
				if err = jsoncodec.DecodeObject(val, func(k, v []byte, vdt jsonparser.ValueType) error {
					var fErr error
					switch string(k) {
					case "uptime_seconds":
						rt.UptimeSeconds, fErr = jsoncodec.Int64(v, vdt)
					case "watching":
						rt.Watching, fErr = jsoncodec.Bool(v, vdt)
					case "watch_degraded":
						rt.WatchDegraded, fErr = jsoncodec.Bool(v, vdt)
					case "watched_dirs":
						rt.WatchedDirs, fErr = jsoncodec.Int(v, vdt)
					case "git_polling":
						rt.GitPolling, fErr = jsoncodec.Bool(v, vdt)
					case "git_pulls_applied":
						rt.GitPullsApplied, fErr = jsoncodec.Int64(v, vdt)
					case "github_polling":
						rt.GitHubPolling, fErr = jsoncodec.Bool(v, vdt)
					case "repo_changes_applied":
						rt.RepoChangesApplied, fErr = jsoncodec.Int64(v, vdt)
					case "last_git_poll":
						rt.LastGitPoll, fErr = jsoncodec.String(v, vdt, scratch)
					case "last_repo_sync":
						rt.LastRepoSync, fErr = jsoncodec.String(v, vdt, scratch)
					case "last_github_sync":
						rt.LastGitHubSync, fErr = jsoncodec.String(v, vdt, scratch)
					case "last_maintain":
						rt.LastMaintain, fErr = jsoncodec.String(v, vdt, scratch)
					case "last_git_skip":
						rt.LastGitSkip, fErr = jsoncodec.String(v, vdt, scratch)
					case "last_git_error":
						rt.LastGitError, fErr = jsoncodec.String(v, vdt, scratch)
					case "last_repo_error":
						rt.LastRepoError, fErr = jsoncodec.String(v, vdt, scratch)
					case "last_github_error":
						rt.LastGitHubError, fErr = jsoncodec.String(v, vdt, scratch)
					case "initial_syncing":
						rt.InitialSyncing, fErr = jsoncodec.Bool(v, vdt)
					}
					return fErr
				}); err == nil {
					rep.Daemon = &rt
				}
			}
		}
		return err
	})
}

func decodeMultiStatusReport(data []byte, out *MultiStatusReport) error {
	*out = MultiStatusReport{}
	var scratch []byte
	return jsoncodec.DecodeObjectStrict(data, func(key, val []byte, dt jsonparser.ValueType) error {
		var err error
		switch string(key) {
		case "multi_repo":
			out.MultiRepo, err = jsoncodec.Bool(val, dt)
		case "socket_path":
			out.SocketPath, err = jsoncodec.String(val, dt, &scratch)
		case "http_addr":
			out.HTTPAddr, err = jsoncodec.String(val, dt, &scratch)
		case "default_repo":
			out.DefaultRepo, err = jsoncodec.String(val, dt, &scratch)
		case "repo_count":
			out.RepoCount, err = jsoncodec.Int(val, dt)
		case "overall_health":
			out.OverallHealth, err = jsoncodec.String(val, dt, &scratch)
		case "backfill_queue":
			out.BackfillQueue, err = jsoncodec.StringSlice(val, dt, &scratch)
		case "summaries":
			if dt == jsonparser.Array {
				err = jsoncodec.DecodeArray(val, func(elem []byte, elemType jsonparser.ValueType) error {
					if elemType != jsonparser.Object {
						return fmt.Errorf("expected summary object, got %s", elemType)
					}
					var s RepoSummary
					if sErr := decodeRepoSummary(elem, &s, &scratch); sErr != nil {
						return sErr
					}
					out.Summaries = append(out.Summaries, s)
					return nil
				})
			}
		case "repos":
			if dt == jsonparser.Object {
				out.Repos = make(map[string]StatusReport)
				err = jsoncodec.DecodeObject(val, func(rk, rv []byte, rdt jsonparser.ValueType) error {
					if rdt != jsonparser.Object {
						return nil
					}
					var rep StatusReport
					if rErr := decodeStatusReport(rv, &rep, &scratch); rErr != nil {
						return rErr
					}
					out.Repos[string(rk)] = rep
					return nil
				})
			}
		}
		return err
	})
}
