package search

import (
	"fmt"

	"github.com/buger/jsonparser"

	"github.com/tree-db/treedb-repo-mcp/internal/ingest/extract"
	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
	"github.com/tree-db/treedb-repo-mcp/internal/okf"
)

func decodeStoredPackedCalls(raw []byte, out *[]storedPackedCall) error {
	var scratch []byte
	return jsoncodec.DecodeArray(raw, func(elem []byte, dt jsonparser.ValueType) error {
		if dt != jsonparser.Object {
			return fmt.Errorf("expected packed call object, got %s", dt)
		}
		var c storedPackedCall
		if err := jsoncodec.DecodeObject(elem, func(k, v []byte, vdt jsonparser.ValueType) error {
			var err error
			switch string(k) {
			case "n":
				c.CalleeName, err = jsoncodec.String(v, vdt, &scratch)
			case "q":
				c.CalleeQualifiedName, err = jsoncodec.String(v, vdt, &scratch)
			case "l":
				c.Line, err = jsoncodec.Int(v, vdt)
			case "s":
				c.Snippet, err = jsoncodec.String(v, vdt, &scratch)
			}
			return err
		}); err != nil {
			return err
		}
		*out = append(*out, c)
		return nil
	})
}

func decodeStoredEdgeDoc(data []byte, doc *storedEdgeDoc) error {
	*doc = storedEdgeDoc{}
	var scratch []byte
	return jsoncodec.DecodeObject(data, func(key, val []byte, dt jsonparser.ValueType) error {
		var err error
		switch string(key) {
		case "id":
			doc.ID, err = jsoncodec.String(val, dt, &scratch)
		case "caller_name":
			doc.CallerName, err = jsoncodec.String(val, dt, &scratch)
		case "caller_lower":
			doc.CallerLower, err = jsoncodec.String(val, dt, &scratch)
		case "caller_qualified_name":
			doc.CallerQualifiedName, err = jsoncodec.String(val, dt, &scratch)
		case "caller_kind":
			doc.CallerKind, err = jsoncodec.String(val, dt, &scratch)
		case "caller_start_line":
			doc.CallerStartLine, err = jsoncodec.Int(val, dt)
		case "caller_end_line":
			doc.CallerEndLine, err = jsoncodec.Int(val, dt)
		case "callee_name":
			doc.CalleeName, err = jsoncodec.String(val, dt, &scratch)
		case "callee_lower":
			doc.CalleeLower, err = jsoncodec.String(val, dt, &scratch)
		case "callee_qualified_name":
			doc.CalleeQualifiedName, err = jsoncodec.String(val, dt, &scratch)
		case "kind":
			doc.Kind, err = jsoncodec.String(val, dt, &scratch)
		case "lang":
			doc.Lang, err = jsoncodec.String(val, dt, &scratch)
		case "path":
			doc.Path, err = jsoncodec.String(val, dt, &scratch)
		case "top_dir":
			doc.TopDir, err = jsoncodec.String(val, dt, &scratch)
		case "line":
			doc.Line, err = jsoncodec.Int(val, dt)
		case "snippet":
			doc.Snippet, err = jsoncodec.String(val, dt, &scratch)
		}
		return err
	})
}

func decodeStoredCallerEdgesDoc(data []byte, doc *storedCallerEdgesDoc) error {
	*doc = storedCallerEdgesDoc{}
	var scratch []byte
	return jsoncodec.DecodeObject(data, func(key, val []byte, dt jsonparser.ValueType) error {
		var err error
		switch string(key) {
		case "cn":
			doc.CallerName, err = jsoncodec.String(val, dt, &scratch)
		case "cl":
			doc.CallerLower, err = jsoncodec.String(val, dt, &scratch)
		case "cq":
			doc.CallerQualifiedName, err = jsoncodec.String(val, dt, &scratch)
		case "ck":
			doc.CallerKind, err = jsoncodec.String(val, dt, &scratch)
		case "cs":
			doc.CallerStartLine, err = jsoncodec.Int(val, dt)
		case "ce":
			doc.CallerEndLine, err = jsoncodec.Int(val, dt)
		case "lg":
			doc.Lang, err = jsoncodec.String(val, dt, &scratch)
		case "p":
			doc.Path, err = jsoncodec.String(val, dt, &scratch)
		case "td":
			doc.TopDir, err = jsoncodec.String(val, dt, &scratch)
		case "chunk_parent":
			doc.ChunkParent, err = jsoncodec.String(val, dt, &scratch)
		case "callees":
			doc.Callees, err = jsoncodec.StringSlice(val, dt, &scratch)
		case "m":
			doc.CallsRaw, err = jsoncodec.RawMap(val, dt)
		}
		return err
	})
}

func decodeRepoChunkDoc(data []byte, doc *repoChunkDoc) error {
	*doc = repoChunkDoc{}
	var scratch []byte
	return jsoncodec.DecodeObject(data, func(key, val []byte, dt jsonparser.ValueType) error {
		var err error
		switch string(key) {
		case "path":
			doc.Path, err = jsoncodec.String(val, dt, &scratch)
		case "title":
			doc.Title, err = jsoncodec.String(val, dt, &scratch)
		case "heading":
			doc.Heading, err = jsoncodec.String(val, dt, &scratch)
		case "body":
			doc.Body, err = jsoncodec.String(val, dt, &scratch)
		case "chunk_parent":
			doc.ChunkParent, err = jsoncodec.String(val, dt, &scratch)
		case "chunk_ordinal":
			doc.ChunkOrdinal, err = jsoncodec.Int(val, dt)
		case "meta":
			if dt == jsonparser.Object {
				err = jsoncodec.DecodeObject(val, func(mk, mv []byte, mdt jsonparser.ValueType) error {
					var mErr error
					switch string(mk) {
					case "top_dir":
						doc.Meta.TopDir, mErr = jsoncodec.String(mv, mdt, &scratch)
					case "sub_dir":
						doc.Meta.SubDir, mErr = jsoncodec.String(mv, mdt, &scratch)
					case "ext":
						doc.Meta.Ext, mErr = jsoncodec.String(mv, mdt, &scratch)
					case "lang":
						doc.Meta.Lang, mErr = jsoncodec.String(mv, mdt, &scratch)
					case "start_line":
						doc.Meta.StartLine, mErr = jsoncodec.Int(mv, mdt)
					case "end_line":
						doc.Meta.EndLine, mErr = jsoncodec.Int(mv, mdt)
					case "chunk_count":
						doc.Meta.ChunkCount, mErr = jsoncodec.Int(mv, mdt)
					case "updated_at":
						doc.Meta.UpdatedAt, mErr = jsoncodec.Int64(mv, mdt)
					case "media_kind":
						doc.Meta.MediaKind, mErr = jsoncodec.String(mv, mdt, &scratch)
					case "start_page":
						doc.Meta.StartPage, mErr = jsoncodec.Int(mv, mdt)
					case "end_page":
						doc.Meta.EndPage, mErr = jsoncodec.Int(mv, mdt)
					case "page_label":
						doc.Meta.PageLabel, mErr = jsoncodec.String(mv, mdt, &scratch)
					case "author":
						doc.Meta.Author, mErr = jsoncodec.String(mv, mdt, &scratch)
					case "is_references":
						doc.Meta.IsReferences, mErr = jsoncodec.Bool(mv, mdt)
					case "bbox":
						if mdt == jsonparser.Object {
							var bb extract.BBox
							mErr = decodeExtractBBox(mv, &bb, &scratch)
							if mErr == nil {
								doc.Meta.BBox = &bb
							}
						}
					case "okf_bundle":
						doc.Meta.OKFBundle, mErr = jsoncodec.String(mv, mdt, &scratch)
					case "okf_type":
						doc.Meta.OKFType, mErr = jsoncodec.String(mv, mdt, &scratch)
					case "okf_tags":
						doc.Meta.OKFTags, mErr = jsoncodec.StringSlice(mv, mdt, &scratch)
					case "okf_status":
						doc.Meta.OKFStatus, mErr = jsoncodec.String(mv, mdt, &scratch)
					case "okf_trust":
						doc.Meta.OKFTrust, mErr = jsoncodec.String(mv, mdt, &scratch)
					case "okf_stale_after":
						doc.Meta.OKFStaleAfter, mErr = jsoncodec.Int64(mv, mdt)
					case "okf_has_stale_after":
						doc.Meta.OKFHasStaleAfter, mErr = jsoncodec.Bool(mv, mdt)
					case "okf_stale_malformed":
						doc.Meta.OKFStaleMalformed, mErr = jsoncodec.Bool(mv, mdt)
					case "okf_superseded_by":
						doc.Meta.OKFSupersededBy, mErr = jsoncodec.String(mv, mdt, &scratch)
					case "okf_attested":
						doc.Meta.OKFAttested, mErr = jsoncodec.Bool(mv, mdt)
					}
					return mErr
				})
			} else if dt != jsonparser.Null {
				err = fmt.Errorf("expected meta object, got %s", dt)
			}
		}
		return err
	})
}

func decodeGHItemDoc(data []byte, doc *ghItemDoc) error {
	*doc = ghItemDoc{}
	var scratch []byte
	return jsoncodec.DecodeObject(data, func(key, val []byte, dt jsonparser.ValueType) error {
		var err error
		switch string(key) {
		case "title":
			doc.Title, err = jsoncodec.String(val, dt, &scratch)
		case "labels_text":
			doc.LabelsText, err = jsoncodec.String(val, dt, &scratch)
		case "files_changed":
			doc.FilesChanged, err = jsoncodec.String(val, dt, &scratch)
		case "body":
			doc.Body, err = jsoncodec.String(val, dt, &scratch)
		case "chunk_ordinal":
			doc.ChunkOrdinal, err = jsoncodec.Int(val, dt)
		case "meta":
			if dt == jsonparser.Object {
				err = jsoncodec.DecodeObject(val, func(mk, mv []byte, mdt jsonparser.ValueType) error {
					var mErr error
					switch string(mk) {
					case "kind":
						doc.Meta.Kind, mErr = jsoncodec.String(mv, mdt, &scratch)
					case "number":
						doc.Meta.Number, mErr = jsoncodec.Int64(mv, mdt)
					case "state":
						doc.Meta.State, mErr = jsoncodec.String(mv, mdt, &scratch)
					case "is_draft":
						doc.Meta.IsDraft, mErr = jsoncodec.Bool(mv, mdt)
					case "head_sha":
						doc.Meta.HeadSHA, mErr = jsoncodec.String(mv, mdt, &scratch)
					case "base_sha":
						doc.Meta.BaseSHA, mErr = jsoncodec.String(mv, mdt, &scratch)
					case "head_ref_name":
						doc.Meta.HeadRefName, mErr = jsoncodec.String(mv, mdt, &scratch)
					case "base_ref_name":
						doc.Meta.BaseRefName, mErr = jsoncodec.String(mv, mdt, &scratch)
					case "author":
						doc.Meta.Author, mErr = jsoncodec.String(mv, mdt, &scratch)
					case "is_bot":
						doc.Meta.IsBot, mErr = jsoncodec.Bool(mv, mdt)
					case "url":
						doc.Meta.URL, mErr = jsoncodec.String(mv, mdt, &scratch)
					case "labels":
						doc.Meta.Labels, mErr = jsoncodec.StringSlice(mv, mdt, &scratch)
					case "files_changed":
						doc.Meta.FilesChanged, mErr = jsoncodec.StringSlice(mv, mdt, &scratch)
					case "chunk_count":
						doc.Meta.ChunkCount, mErr = jsoncodec.Int(mv, mdt)
					case "start_rune":
						doc.Meta.StartRune, mErr = jsoncodec.Int(mv, mdt)
					case "end_rune":
						doc.Meta.EndRune, mErr = jsoncodec.Int(mv, mdt)
					case "created_at":
						doc.Meta.CreatedAt, mErr = jsoncodec.Int64(mv, mdt)
					case "updated_at":
						doc.Meta.UpdatedAt, mErr = jsoncodec.Int64(mv, mdt)
					}
					return mErr
				})
			} else if dt != jsonparser.Null {
				err = fmt.Errorf("expected meta object, got %s", dt)
			}
		}
		return err
	})
}

func decodeGHCommentDoc(data []byte, doc *ghCommentDoc) error {
	*doc = ghCommentDoc{}
	var scratch []byte
	return jsoncodec.DecodeObject(data, func(key, val []byte, dt jsonparser.ValueType) error {
		var err error
		switch string(key) {
		case "review_path":
			doc.ReviewPath, err = jsoncodec.String(val, dt, &scratch)
		case "parent_title":
			doc.ParentTitle, err = jsoncodec.String(val, dt, &scratch)
		case "body":
			doc.Body, err = jsoncodec.String(val, dt, &scratch)
		case "chunk_ordinal":
			doc.ChunkOrdinal, err = jsoncodec.Int(val, dt)
		case "meta":
			if dt == jsonparser.Object {
				err = jsoncodec.DecodeObject(val, func(mk, mv []byte, mdt jsonparser.ValueType) error {
					var mErr error
					switch string(mk) {
					case "parent_kind":
						doc.Meta.ParentKind, mErr = jsoncodec.String(mv, mdt, &scratch)
					case "parent_number":
						doc.Meta.ParentNumber, mErr = jsoncodec.Int64(mv, mdt)
					case "parent_url":
						doc.Meta.ParentURL, mErr = jsoncodec.String(mv, mdt, &scratch)
					case "comment_id":
						doc.Meta.CommentID, mErr = jsoncodec.String(mv, mdt, &scratch)
					case "comment_kind":
						doc.Meta.CommentKind, mErr = jsoncodec.String(mv, mdt, &scratch)
					case "author":
						doc.Meta.Author, mErr = jsoncodec.String(mv, mdt, &scratch)
					case "is_bot":
						doc.Meta.IsBot, mErr = jsoncodec.Bool(mv, mdt)
					case "state":
						doc.Meta.State, mErr = jsoncodec.String(mv, mdt, &scratch)
					case "review_path":
						doc.Meta.ReviewPath, mErr = jsoncodec.String(mv, mdt, &scratch)
					case "review_line":
						doc.Meta.ReviewLine, mErr = jsoncodec.Int(mv, mdt)
					case "url":
						doc.Meta.URL, mErr = jsoncodec.String(mv, mdt, &scratch)
					case "chunk_count":
						doc.Meta.ChunkCount, mErr = jsoncodec.Int(mv, mdt)
					case "start_rune":
						doc.Meta.StartRune, mErr = jsoncodec.Int(mv, mdt)
					case "end_rune":
						doc.Meta.EndRune, mErr = jsoncodec.Int(mv, mdt)
					case "created_at":
						doc.Meta.CreatedAt, mErr = jsoncodec.Int64(mv, mdt)
					case "updated_at":
						doc.Meta.UpdatedAt, mErr = jsoncodec.Int64(mv, mdt)
					}
					return mErr
				})
			} else if dt != jsonparser.Null {
				err = fmt.Errorf("expected meta object, got %s", dt)
			}
		}
		return err
	})
}

func decodeStoredSymbolDoc(data []byte, doc *storedSymbolDoc) error {
	*doc = storedSymbolDoc{}
	var scratch []byte
	return jsoncodec.DecodeObject(data, func(key, val []byte, dt jsonparser.ValueType) error {
		var err error
		switch string(key) {
		case "id":
			doc.ID, err = jsoncodec.String(val, dt, &scratch)
		case "name":
			doc.Name, err = jsoncodec.String(val, dt, &scratch)
		case "name_lower":
			doc.NameLower, err = jsoncodec.String(val, dt, &scratch)
		case "qualified_name":
			doc.QualifiedName, err = jsoncodec.String(val, dt, &scratch)
		case "kind":
			doc.Kind, err = jsoncodec.String(val, dt, &scratch)
		case "lang":
			doc.Lang, err = jsoncodec.String(val, dt, &scratch)
		case "path":
			doc.Path, err = jsoncodec.String(val, dt, &scratch)
		case "top_dir":
			doc.TopDir, err = jsoncodec.String(val, dt, &scratch)
		case "start_line":
			doc.StartLine, err = jsoncodec.Int(val, dt)
		case "end_line":
			doc.EndLine, err = jsoncodec.Int(val, dt)
		case "sig":
			doc.Sig, err = jsoncodec.String(val, dt, &scratch)
		case "is_def":
			doc.IsDef, err = jsoncodec.Bool(val, dt)
		case "is_exported":
			doc.IsExported, err = jsoncodec.Bool(val, dt)
		}
		return err
	})
}

// DecodeCodeOptions decodes CodeOptions JSON payload strictly.
func DecodeCodeOptions(data []byte, out *CodeOptions) error {
	*out = CodeOptions{}
	var scratch []byte
	return jsoncodec.DecodeObjectStrict(data, func(key, val []byte, dt jsonparser.ValueType) error {
		var err error
		switch string(key) {
		case "query":
			out.Query, err = jsoncodec.String(val, dt, &scratch)
		case "queries":
			out.Queries, err = jsoncodec.StringSlice(val, dt, &scratch)
		case "ref":
			out.Ref, err = jsoncodec.String(val, dt, &scratch)
		case "mode":
			out.Mode, err = jsoncodec.String(val, dt, &scratch)
		case "vector_mode":
			out.VectorMode, err = jsoncodec.String(val, dt, &scratch)
		case "operator":
			out.Operator, err = jsoncodec.String(val, dt, &scratch)
		case "query_mode":
			out.QueryMode, err = jsoncodec.String(val, dt, &scratch)
		case "fuzzy":
			out.Fuzzy, err = jsoncodec.String(val, dt, &scratch)
		case "top_dir":
			out.TopDir, err = jsoncodec.String(val, dt, &scratch)
		case "sub_dir":
			out.SubDir, err = jsoncodec.String(val, dt, &scratch)
		case "ext":
			out.Ext, err = jsoncodec.String(val, dt, &scratch)
		case "lang":
			out.Lang, err = jsoncodec.String(val, dt, &scratch)
		case "path":
			out.Path, err = jsoncodec.String(val, dt, &scratch)
		case "path_prefix":
			out.PathPrefix, err = jsoncodec.String(val, dt, &scratch)
		case "path_glob":
			out.PathGlob, err = jsoncodec.String(val, dt, &scratch)
		case "exclude_tests":
			out.ExcludeTests, err = jsoncodec.Bool(val, dt)
		case "author":
			out.Author, err = jsoncodec.String(val, dt, &scratch)
		case "page_min":
			out.PageMin, err = jsoncodec.Int(val, dt)
		case "page_max":
			out.PageMax, err = jsoncodec.Int(val, dt)
		case "top_k":
			out.TopK, err = jsoncodec.Int(val, dt)
		case "max_chunks_per_file":
			out.MaxChunksPerFile, err = jsoncodec.Int(val, dt)
		case "response_mode":
			out.ResponseMode, err = jsoncodec.String(val, dt, &scratch)
		case "max_passage_runes":
			out.MaxPassageRunes, err = jsoncodec.Int(val, dt)
		case "dedupe_content":
			out.DedupeContent, err = jsoncodec.BoolPtr(val, dt)
		case "explain":
			out.Explain, err = jsoncodec.Bool(val, dt)
		}
		return err
	})
}

// DecodeGitHubOptions decodes GitHubOptions JSON payload strictly.
func DecodeGitHubOptions(data []byte, out *GitHubOptions) error {
	*out = GitHubOptions{}
	var scratch []byte
	return jsoncodec.DecodeObjectStrict(data, func(key, val []byte, dt jsonparser.ValueType) error {
		var err error
		switch string(key) {
		case "query":
			out.Query, err = jsoncodec.String(val, dt, &scratch)
		case "scope":
			out.Scope, err = jsoncodec.String(val, dt, &scratch)
		case "mode":
			out.Mode, err = jsoncodec.String(val, dt, &scratch)
		case "vector_mode":
			out.VectorMode, err = jsoncodec.String(val, dt, &scratch)
		case "operator":
			out.Operator, err = jsoncodec.String(val, dt, &scratch)
		case "query_mode":
			out.QueryMode, err = jsoncodec.String(val, dt, &scratch)
		case "fuzzy":
			out.Fuzzy, err = jsoncodec.String(val, dt, &scratch)
		case "state":
			out.State, err = jsoncodec.String(val, dt, &scratch)
		case "author":
			out.Author, err = jsoncodec.String(val, dt, &scratch)
		case "exclude_bots":
			out.ExcludeBots, err = jsoncodec.Bool(val, dt)
		case "label":
			out.Label, err = jsoncodec.String(val, dt, &scratch)
		case "comment_kind":
			out.CommentKind, err = jsoncodec.String(val, dt, &scratch)
		case "number_min":
			out.NumberMin, err = jsoncodec.Int(val, dt)
		case "number_max":
			out.NumberMax, err = jsoncodec.Int(val, dt)
		case "updated_after":
			out.UpdatedAfter, err = jsoncodec.String(val, dt, &scratch)
		case "updated_before":
			out.UpdatedBefore, err = jsoncodec.String(val, dt, &scratch)
		case "top_k":
			out.TopK, err = jsoncodec.Int(val, dt)
		case "max_per_thread":
			out.MaxPerThread, err = jsoncodec.Int(val, dt)
		case "response_mode":
			out.ResponseMode, err = jsoncodec.String(val, dt, &scratch)
		case "max_passage_runes":
			out.MaxPassageRunes, err = jsoncodec.Int(val, dt)
		case "explain":
			out.Explain, err = jsoncodec.Bool(val, dt)
		}
		return err
	})
}

// DecodeGitHubOpenOptions decodes GitHubOpenOptions JSON payload strictly.
func DecodeGitHubOpenOptions(data []byte, out *GitHubOpenOptions) error {
	*out = GitHubOpenOptions{}
	var scratch []byte
	return jsoncodec.DecodeObjectStrict(data, func(key, val []byte, dt jsonparser.ValueType) error {
		var err error
		switch string(key) {
		case "scope":
			out.Scope, err = jsoncodec.String(val, dt, &scratch)
		case "state":
			out.State, err = jsoncodec.String(val, dt, &scratch)
		case "label":
			out.Label, err = jsoncodec.String(val, dt, &scratch)
		case "author":
			out.Author, err = jsoncodec.String(val, dt, &scratch)
		case "exclude_bots":
			out.ExcludeBots, err = jsoncodec.Bool(val, dt)
		case "number_min":
			out.NumberMin, err = jsoncodec.Int(val, dt)
		case "number_max":
			out.NumberMax, err = jsoncodec.Int(val, dt)
		case "updated_after":
			out.UpdatedAfter, err = jsoncodec.String(val, dt, &scratch)
		case "updated_before":
			out.UpdatedBefore, err = jsoncodec.String(val, dt, &scratch)
		case "limit":
			out.Limit, err = jsoncodec.Int(val, dt)
		case "include_body_preview":
			out.IncludeBodyPreview, err = jsoncodec.Bool(val, dt)
		}
		return err
	})
}

// DecodePhraseOptions decodes PhraseOptions JSON payload strictly.
func DecodePhraseOptions(data []byte, out *PhraseOptions) error {
	*out = PhraseOptions{}
	var scratch []byte
	return jsoncodec.DecodeObjectStrict(data, func(key, val []byte, dt jsonparser.ValueType) error {
		var err error
		switch string(key) {
		case "phrase":
			out.Phrase, err = jsoncodec.String(val, dt, &scratch)
		case "phrases":
			out.Phrases, err = jsoncodec.StringSlice(val, dt, &scratch)
		case "ref":
			out.Ref, err = jsoncodec.String(val, dt, &scratch)
		case "slop":
			out.Slop, err = jsoncodec.Int(val, dt)
		case "collection":
			out.Collection, err = jsoncodec.String(val, dt, &scratch)
		case "top_dir":
			out.TopDir, err = jsoncodec.String(val, dt, &scratch)
		case "ext":
			out.Ext, err = jsoncodec.String(val, dt, &scratch)
		case "exclude_bots":
			out.ExcludeBots, err = jsoncodec.Bool(val, dt)
		case "exclude_tests":
			out.ExcludeTests, err = jsoncodec.Bool(val, dt)
		case "state":
			out.State, err = jsoncodec.String(val, dt, &scratch)
		case "body_only":
			out.BodyOnly, err = jsoncodec.Bool(val, dt)
		case "exact_literal":
			out.ExactLiteral, err = jsoncodec.Bool(val, dt)
		case "dedupe_content":
			out.DedupeContent, err = jsoncodec.Bool(val, dt)
		case "top_k":
			out.TopK, err = jsoncodec.Int(val, dt)
		case "max_per_parent":
			out.MaxPerParent, err = jsoncodec.Int(val, dt)
		case "response_mode":
			out.ResponseMode, err = jsoncodec.String(val, dt, &scratch)
		case "max_passage_runes":
			out.MaxPassageRunes, err = jsoncodec.Int(val, dt)
		case "explain":
			out.Explain, err = jsoncodec.Bool(val, dt)
		}
		return err
	})
}

// DecodeUnifiedOptions decodes UnifiedOptions JSON payload strictly.
func DecodeUnifiedOptions(data []byte, out *UnifiedOptions) error {
	*out = UnifiedOptions{}
	var scratch []byte
	return jsoncodec.DecodeObjectStrict(data, func(key, val []byte, dt jsonparser.ValueType) error {
		var err error
		switch string(key) {
		case "query":
			out.Query, err = jsoncodec.String(val, dt, &scratch)
		case "queries":
			out.Queries, err = jsoncodec.StringSlice(val, dt, &scratch)
		case "ref":
			out.Ref, err = jsoncodec.String(val, dt, &scratch)
		case "sources":
			out.Sources, err = jsoncodec.StringSlice(val, dt, &scratch)
		case "mode":
			out.Mode, err = jsoncodec.String(val, dt, &scratch)
		case "vector_mode":
			out.VectorMode, err = jsoncodec.String(val, dt, &scratch)
		case "operator":
			out.Operator, err = jsoncodec.String(val, dt, &scratch)
		case "query_mode":
			out.QueryMode, err = jsoncodec.String(val, dt, &scratch)
		case "fuzzy":
			out.Fuzzy, err = jsoncodec.String(val, dt, &scratch)
		case "exclude_bots":
			out.ExcludeBots, err = jsoncodec.Bool(val, dt)
		case "author":
			out.Author, err = jsoncodec.String(val, dt, &scratch)
		case "page_min":
			out.PageMin, err = jsoncodec.Int(val, dt)
		case "page_max":
			out.PageMax, err = jsoncodec.Int(val, dt)
		case "top_k":
			out.TopK, err = jsoncodec.Int(val, dt)
		case "max_per_parent":
			out.MaxPerParent, err = jsoncodec.Int(val, dt)
		case "response_mode":
			out.ResponseMode, err = jsoncodec.String(val, dt, &scratch)
		case "max_passage_runes":
			out.MaxPassageRunes, err = jsoncodec.Int(val, dt)
		case "dedupe_content":
			out.DedupeContent, err = jsoncodec.BoolPtr(val, dt)
		case "explain":
			out.Explain, err = jsoncodec.Bool(val, dt)
		}
		return err
	})
}

// DecodeSymbolOptions decodes SymbolOptions JSON payload strictly.
func DecodeSymbolOptions(data []byte, out *SymbolOptions) error {
	*out = SymbolOptions{}
	var scratch []byte
	return jsoncodec.DecodeObjectStrict(data, func(key, val []byte, dt jsonparser.ValueType) error {
		var err error
		switch string(key) {
		case "name":
			out.Name, err = jsoncodec.String(val, dt, &scratch)
		case "names":
			out.Names, err = jsoncodec.StringSlice(val, dt, &scratch)
		case "query":
			out.Query, err = jsoncodec.String(val, dt, &scratch)
		case "path":
			out.Path, err = jsoncodec.String(val, dt, &scratch)
		case "paths":
			out.Paths, err = jsoncodec.StringSlice(val, dt, &scratch)
		case "path_prefix":
			out.PathPrefix, err = jsoncodec.String(val, dt, &scratch)
		case "ref":
			out.Ref, err = jsoncodec.String(val, dt, &scratch)
		case "kind":
			out.Kind, err = jsoncodec.String(val, dt, &scratch)
		case "lang":
			out.Lang, err = jsoncodec.String(val, dt, &scratch)
		case "top_dir":
			out.TopDir, err = jsoncodec.String(val, dt, &scratch)
		case "defs_only":
			out.DefsOnly, err = jsoncodec.Bool(val, dt)
		case "include_body":
			out.IncludeBody, err = jsoncodec.Bool(val, dt)
		case "top_k":
			out.TopK, err = jsoncodec.Int(val, dt)
		}
		return err
	})
}

// DecodeCodeGraphOptions decodes CodeGraphOptions JSON payload strictly.
func DecodeCodeGraphOptions(data []byte, out *CodeGraphOptions) error {
	*out = CodeGraphOptions{}
	var scratch []byte
	return jsoncodec.DecodeObjectStrict(data, func(key, val []byte, dt jsonparser.ValueType) error {
		var err error
		switch string(key) {
		case "symbol":
			out.Symbol, err = jsoncodec.String(val, dt, &scratch)
		case "symbols":
			out.Symbols, err = jsoncodec.StringSlice(val, dt, &scratch)
		case "name":
			out.Name, err = jsoncodec.String(val, dt, &scratch)
		case "query":
			out.Query, err = jsoncodec.String(val, dt, &scratch)
		case "target":
			out.Target, err = jsoncodec.String(val, dt, &scratch)
		case "path":
			out.Path, err = jsoncodec.String(val, dt, &scratch)
		case "path_prefix":
			out.PathPrefix, err = jsoncodec.String(val, dt, &scratch)
		case "method":
			out.Method, err = jsoncodec.String(val, dt, &scratch)
		case "ref":
			out.Ref, err = jsoncodec.String(val, dt, &scratch)
		case "mode":
			out.Mode, err = jsoncodec.String(val, dt, &scratch)
		case "depth":
			out.Depth, err = jsoncodec.Int(val, dt)
		case "include_body":
			out.IncludeBody, err = jsoncodec.Bool(val, dt)
		case "include_tests":
			out.IncludeTests, err = jsoncodec.BoolPtr(val, dt)
		case "summary_only":
			out.SummaryOnly, err = jsoncodec.Bool(val, dt)
		case "top_k":
			out.TopK, err = jsoncodec.Int(val, dt)
		}
		return err
	})
}

func decodeExtractBBox(data []byte, out *extract.BBox, scratch *[]byte) error {
	*out = extract.BBox{}
	return jsoncodec.DecodeObject(data, func(key, val []byte, dt jsonparser.ValueType) error {
		var err error
		switch string(key) {
		case "page":
			out.Page, err = jsoncodec.Int(val, dt)
		case "x0":
			out.X0, err = jsoncodec.Float64(val, dt)
		case "y0":
			out.Y0, err = jsoncodec.Float64(val, dt)
		case "x1":
			out.X1, err = jsoncodec.Float64(val, dt)
		case "y1":
			out.Y1, err = jsoncodec.Float64(val, dt)
		case "kind":
			out.Kind, err = jsoncodec.String(val, dt, scratch)
		}
		return err
	})
}

type storedPageChunkMap struct {
	PageNum   int
	PageLabel string
	ChunkIDs  []string
	StartLine int
	EndLine   int
	StartByte int
	EndByte   int
	OCRUsed   bool
	Complex   bool
}

type storedDocOutline struct {
	Path              string
	DocTitle          string
	DocAuthor         string
	PageCount         int
	ExtractorVersion  string
	DocIDs            []string
	ComplexPages      []int
	Outline           []extract.OutlineNode
	Captions          []extract.CaptionAnchor
	Pages             []storedPageChunkMap
	OKFRole           string
	OKFBundle         string
	OKFSpecVersion    string
	OKFType           string
	OKFDescription    string
	OKFLicense        string
	OKFTags           []string
	OKFStatus         string
	OKFTrust          string
	OKFStaleAfter     int64
	OKFHasStaleAfter  bool
	OKFStaleMalformed bool
	OKFSupersededBy   string
	OKFAttested       bool
	OKFFindings       []okf.Finding
}

func decodeStoredDocOutline(data []byte, out *storedDocOutline) error {
	*out = storedDocOutline{}
	var scratch []byte
	return jsoncodec.DecodeObject(data, func(key, val []byte, dt jsonparser.ValueType) error {
		var err error
		switch string(key) {
		case "path":
			out.Path, err = jsoncodec.String(val, dt, &scratch)
		case "doc_title":
			out.DocTitle, err = jsoncodec.String(val, dt, &scratch)
		case "doc_author":
			out.DocAuthor, err = jsoncodec.String(val, dt, &scratch)
		case "page_count":
			out.PageCount, err = jsoncodec.Int(val, dt)
		case "extractor_version":
			out.ExtractorVersion, err = jsoncodec.String(val, dt, &scratch)
		case "doc_ids":
			out.DocIDs, err = jsoncodec.StringSlice(val, dt, &scratch)
		case "complex_pages":
			if dt == jsonparser.Array {
				err = jsoncodec.DecodeArray(val, func(elem []byte, edt jsonparser.ValueType) error {
					n, nErr := jsoncodec.Int(elem, edt)
					if nErr != nil {
						return nErr
					}
					out.ComplexPages = append(out.ComplexPages, n)
					return nil
				})
			}
		case "outline":
			if dt == jsonparser.Array {
				err = jsoncodec.DecodeArray(val, func(elem []byte, edt jsonparser.ValueType) error {
					if edt != jsonparser.Object {
						return nil
					}
					var node extract.OutlineNode
					if nErr := jsoncodec.DecodeObject(elem, func(k, v []byte, vdt jsonparser.ValueType) error {
						var fErr error
						switch string(k) {
						case "title":
							node.Title, fErr = jsoncodec.String(v, vdt, &scratch)
						case "level":
							node.Level, fErr = jsoncodec.Int(v, vdt)
						case "page":
							node.Page, fErr = jsoncodec.Int(v, vdt)
						}
						return fErr
					}); nErr != nil {
						return nErr
					}
					out.Outline = append(out.Outline, node)
					return nil
				})
			}
		case "captions":
			if dt == jsonparser.Array {
				err = jsoncodec.DecodeArray(val, func(elem []byte, edt jsonparser.ValueType) error {
					if edt != jsonparser.Object {
						return nil
					}
					var ca extract.CaptionAnchor
					if cErr := jsoncodec.DecodeObject(elem, func(k, v []byte, vdt jsonparser.ValueType) error {
						var fErr error
						switch string(k) {
						case "kind":
							ca.Kind, fErr = jsoncodec.String(v, vdt, &scratch)
						case "label":
							ca.Label, fErr = jsoncodec.String(v, vdt, &scratch)
						case "text":
							ca.Text, fErr = jsoncodec.String(v, vdt, &scratch)
						case "page":
							ca.Page, fErr = jsoncodec.Int(v, vdt)
						}
						return fErr
					}); cErr != nil {
						return cErr
					}
					out.Captions = append(out.Captions, ca)
					return nil
				})
			}
		case "pages":
			if dt == jsonparser.Array {
				err = jsoncodec.DecodeArray(val, func(elem []byte, edt jsonparser.ValueType) error {
					if edt != jsonparser.Object {
						return nil
					}
					var pm storedPageChunkMap
					if pErr := jsoncodec.DecodeObject(elem, func(k, v []byte, vdt jsonparser.ValueType) error {
						var fErr error
						switch string(k) {
						case "page_num":
							pm.PageNum, fErr = jsoncodec.Int(v, vdt)
						case "page_label":
							pm.PageLabel, fErr = jsoncodec.String(v, vdt, &scratch)
						case "chunk_ids":
							pm.ChunkIDs, fErr = jsoncodec.StringSlice(v, vdt, &scratch)
						case "start_line":
							pm.StartLine, fErr = jsoncodec.Int(v, vdt)
						case "end_line":
							pm.EndLine, fErr = jsoncodec.Int(v, vdt)
						case "start_byte":
							pm.StartByte, fErr = jsoncodec.Int(v, vdt)
						case "end_byte":
							pm.EndByte, fErr = jsoncodec.Int(v, vdt)
						case "ocr_used":
							pm.OCRUsed, fErr = jsoncodec.Bool(v, vdt)
						case "complex":
							pm.Complex, fErr = jsoncodec.Bool(v, vdt)
						}
						return fErr
					}); pErr != nil {
						return pErr
					}
					out.Pages = append(out.Pages, pm)
					return nil
				})
			}
		case "okf_role":
			out.OKFRole, err = jsoncodec.String(val, dt, &scratch)
		case "okf_bundle":
			out.OKFBundle, err = jsoncodec.String(val, dt, &scratch)
		case "okf_spec_version":
			out.OKFSpecVersion, err = jsoncodec.String(val, dt, &scratch)
		case "okf_type":
			out.OKFType, err = jsoncodec.String(val, dt, &scratch)
		case "okf_description":
			out.OKFDescription, err = jsoncodec.String(val, dt, &scratch)
		case "okf_license":
			out.OKFLicense, err = jsoncodec.String(val, dt, &scratch)
		case "okf_tags":
			out.OKFTags, err = jsoncodec.StringSlice(val, dt, &scratch)
		case "okf_status":
			out.OKFStatus, err = jsoncodec.String(val, dt, &scratch)
		case "okf_trust":
			out.OKFTrust, err = jsoncodec.String(val, dt, &scratch)
		case "okf_stale_after":
			out.OKFStaleAfter, err = jsoncodec.Int64(val, dt)
		case "okf_has_stale_after":
			out.OKFHasStaleAfter, err = jsoncodec.Bool(val, dt)
		case "okf_stale_malformed":
			out.OKFStaleMalformed, err = jsoncodec.Bool(val, dt)
		case "okf_superseded_by":
			out.OKFSupersededBy, err = jsoncodec.String(val, dt, &scratch)
		case "okf_attested":
			out.OKFAttested, err = jsoncodec.Bool(val, dt)
		case "okf_findings":
			if dt == jsonparser.Array {
				err = jsoncodec.DecodeArray(val, func(elem []byte, edt jsonparser.ValueType) error {
					if edt != jsonparser.Object {
						return nil
					}
					var f okf.Finding
					if fErr := jsoncodec.DecodeObject(elem, func(k, v []byte, vdt jsonparser.ValueType) error {
						var kErr error
						switch string(k) {
						case "path":
							f.Path, kErr = jsoncodec.String(v, vdt, &scratch)
						case "line":
							f.Line, kErr = jsoncodec.Int(v, vdt)
						case "level":
							f.Level, kErr = jsoncodec.String(v, vdt, &scratch)
						case "code":
							f.Code, kErr = jsoncodec.String(v, vdt, &scratch)
						case "message":
							f.Message, kErr = jsoncodec.String(v, vdt, &scratch)
						}
						return kErr
					}); fErr != nil {
						return fErr
					}
					out.OKFFindings = append(out.OKFFindings, f)
					return nil
				})
			}
		}
		return err
	})
}

// DecodeDocGraphOptions decodes DocGraphOptions JSON payload strictly using buger/jsonparser.
func DecodeDocGraphOptions(data []byte, out *DocGraphOptions) error {
	*out = DocGraphOptions{}
	var scratch []byte
	return jsoncodec.DecodeObjectStrict(data, func(key, val []byte, dt jsonparser.ValueType) error {
		var err error
		switch string(key) {
		case "mode":
			out.Mode, err = jsoncodec.String(val, dt, &scratch)
		case "path":
			out.Path, err = jsoncodec.String(val, dt, &scratch)
		case "target":
			out.Target, err = jsoncodec.String(val, dt, &scratch)
		case "target_path":
			out.TargetPath, err = jsoncodec.String(val, dt, &scratch)
		case "depth":
			out.Depth, err = jsoncodec.Int(val, dt)
		case "top_k":
			out.TopK, err = jsoncodec.Int(val, dt)
		case "ref":
			var refVal string
			refVal, err = jsoncodec.String(val, dt, &scratch)
			if err == nil && refVal != "" {
				return fmt.Errorf("doc_graph does not accept ref parameter (operates on indexed documents)")
			}
		}
		return err
	})
}

type storedDocEdge struct {
	ChunkParent   string
	SourcePath    string
	TargetKey     string
	Kind          string
	Page          int
	Excerpt       string
	TargetMissing bool
}

func decodeStoredDocEdge(data []byte, out *storedDocEdge) error {
	*out = storedDocEdge{}
	var scratch []byte
	return jsoncodec.DecodeObject(data, func(key, val []byte, dt jsonparser.ValueType) error {
		var err error
		switch string(key) {
		case "chunk_parent":
			out.ChunkParent, err = jsoncodec.String(val, dt, &scratch)
		case "source_path":
			out.SourcePath, err = jsoncodec.String(val, dt, &scratch)
		case "target_key":
			out.TargetKey, err = jsoncodec.String(val, dt, &scratch)
		case "kind":
			out.Kind, err = jsoncodec.String(val, dt, &scratch)
		case "page":
			out.Page, err = jsoncodec.Int(val, dt)
		case "excerpt":
			out.Excerpt, err = jsoncodec.String(val, dt, &scratch)
		case "target_missing":
			out.TargetMissing, err = jsoncodec.Bool(val, dt)
		}
		return err
	})
}
