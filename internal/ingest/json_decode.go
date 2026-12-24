package ingest

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/buger/jsonparser"

	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
)

type gqlEnvelope struct {
	Data   jsoncodec.RawMessage
	Errors []graphQLError
}

func decodeGraphQLEnvelope(body []byte, env *gqlEnvelope) error {
	*env = gqlEnvelope{}
	var scratch []byte
	return jsoncodec.DecodeObjectStrict(body, func(key, val []byte, dt jsonparser.ValueType) error {
		switch string(key) {
		case "data":
			env.Data = jsoncodec.RawValue(val, dt)
		case "errors":
			if dt == jsonparser.Null {
				return nil
			}
			if dt != jsonparser.Array {
				return fmt.Errorf("expected errors array, got %s", dt)
			}
			return jsoncodec.DecodeArray(val, func(elem []byte, elemType jsonparser.ValueType) error {
				if elemType != jsonparser.Object {
					return fmt.Errorf("expected graphql error object, got %s", elemType)
				}
				var ge graphQLError
				if err := jsoncodec.DecodeObject(elem, func(k, v []byte, vdt jsonparser.ValueType) error {
					var fErr error
					switch string(k) {
					case "message":
						ge.Message, fErr = jsoncodec.String(v, vdt, &scratch)
					case "type":
						ge.Type, fErr = jsoncodec.String(v, vdt, &scratch)
					}
					return fErr
				}); err != nil {
					return err
				}
				env.Errors = append(env.Errors, ge)
				return nil
			})
		}
		return nil
	})
}

func decodeGQLRateLimit(data []byte, out *gqlRateLimit) error {
	*out = gqlRateLimit{}
	return jsoncodec.DecodeObject(data, func(key, val []byte, dt jsonparser.ValueType) error {
		var err error
		switch string(key) {
		case "cost":
			out.Cost, err = jsoncodec.Int(val, dt)
		case "remaining":
			out.Remaining, err = jsoncodec.Int(val, dt)
		}
		return err
	})
}

func decodeGQLPageInfo(data []byte, out *gqlPageInfo, scratch *[]byte) error {
	*out = gqlPageInfo{}
	return jsoncodec.DecodeObject(data, func(key, val []byte, dt jsonparser.ValueType) error {
		var err error
		switch string(key) {
		case "hasNextPage":
			out.HasNextPage, err = jsoncodec.Bool(val, dt)
		case "endCursor":
			out.EndCursor, err = jsoncodec.String(val, dt, scratch)
		}
		return err
	})
}

func decodeGQLAuthor(val []byte, dt jsonparser.ValueType, scratch *[]byte) (*gqlAuthor, error) {
	if dt == jsonparser.Null {
		return nil, nil
	}
	if dt != jsonparser.Object {
		return nil, fmt.Errorf("expected author object, got %s", dt)
	}
	var a gqlAuthor
	err := jsoncodec.DecodeObject(val, func(key, v []byte, vdt jsonparser.ValueType) error {
		var fErr error
		switch string(key) {
		case "__typename":
			a.TypeName, fErr = jsoncodec.String(v, vdt, scratch)
		case "login":
			a.Login, fErr = jsoncodec.String(v, vdt, scratch)
		}
		return fErr
	})
	if err != nil {
		return nil, err
	}
	return &a, nil
}

func decodeGQLCommentNode(data []byte, out *gqlCommentNode, scratch *[]byte) error {
	*out = gqlCommentNode{}
	return jsoncodec.DecodeObject(data, func(key, val []byte, dt jsonparser.ValueType) error {
		var err error
		switch string(key) {
		case "id":
			out.ID, err = jsoncodec.String(val, dt, scratch)
		case "body":
			out.Body, err = jsoncodec.String(val, dt, scratch)
		case "url":
			out.URL, err = jsoncodec.String(val, dt, scratch)
		case "createdAt":
			out.CreatedAt, err = jsoncodec.DecodeTime(val, dt)
		case "updatedAt":
			out.UpdatedAt, err = jsoncodec.DecodeTime(val, dt)
		case "author":
			out.Author, err = decodeGQLAuthor(val, dt, scratch)
		}
		return err
	})
}

type gqlCommentsConn struct {
	PageInfo gqlPageInfo
	Nodes    []gqlCommentNode
}

func decodeGQLCommentsConn(data []byte, out *gqlCommentsConn, scratch *[]byte) error {
	*out = gqlCommentsConn{}
	return jsoncodec.DecodeObject(data, func(key, val []byte, dt jsonparser.ValueType) error {
		switch string(key) {
		case "pageInfo":
			if dt == jsonparser.Object {
				return decodeGQLPageInfo(val, &out.PageInfo, scratch)
			}
		case "nodes":
			if dt == jsonparser.Null {
				return nil
			}
			if dt != jsonparser.Array {
				return fmt.Errorf("expected comments nodes array, got %s", dt)
			}
			return jsoncodec.DecodeArray(val, func(elem []byte, elemType jsonparser.ValueType) error {
				if elemType == jsonparser.Null {
					return nil
				}
				if elemType != jsonparser.Object {
					return fmt.Errorf("expected comment node object, got %s", elemType)
				}
				var n gqlCommentNode
				if err := decodeGQLCommentNode(elem, &n, scratch); err != nil {
					return err
				}
				out.Nodes = append(out.Nodes, n)
				return nil
			})
		}
		return nil
	})
}

func decodeGQLReviewNode(data []byte, out *gqlReviewNode, scratch *[]byte) error {
	*out = gqlReviewNode{}
	return jsoncodec.DecodeObject(data, func(key, val []byte, dt jsonparser.ValueType) error {
		var err error
		switch string(key) {
		case "id":
			out.ID, err = jsoncodec.String(val, dt, scratch)
		case "body":
			out.Body, err = jsoncodec.String(val, dt, scratch)
		case "state":
			out.State, err = jsoncodec.String(val, dt, scratch)
		case "url":
			out.URL, err = jsoncodec.String(val, dt, scratch)
		case "submittedAt":
			out.SubmittedAt, err = jsoncodec.DecodeTimePtr(val, dt)
		case "createdAt":
			out.CreatedAt, err = jsoncodec.DecodeTime(val, dt)
		case "updatedAt":
			out.UpdatedAt, err = jsoncodec.DecodeTime(val, dt)
		case "author":
			out.Author, err = decodeGQLAuthor(val, dt, scratch)
		}
		return err
	})
}

type gqlReviewsConn struct {
	PageInfo gqlPageInfo
	Nodes    []gqlReviewNode
}

func decodeGQLReviewsConn(data []byte, out *gqlReviewsConn, scratch *[]byte) error {
	*out = gqlReviewsConn{}
	return jsoncodec.DecodeObject(data, func(key, val []byte, dt jsonparser.ValueType) error {
		switch string(key) {
		case "pageInfo":
			if dt == jsonparser.Object {
				return decodeGQLPageInfo(val, &out.PageInfo, scratch)
			}
		case "nodes":
			if dt == jsonparser.Null {
				return nil
			}
			if dt != jsonparser.Array {
				return fmt.Errorf("expected reviews nodes array, got %s", dt)
			}
			return jsoncodec.DecodeArray(val, func(elem []byte, elemType jsonparser.ValueType) error {
				if elemType == jsonparser.Null {
					return nil
				}
				if elemType != jsonparser.Object {
					return fmt.Errorf("expected review node object, got %s", elemType)
				}
				var n gqlReviewNode
				if err := decodeGQLReviewNode(elem, &n, scratch); err != nil {
					return err
				}
				out.Nodes = append(out.Nodes, n)
				return nil
			})
		}
		return nil
	})
}

func decodeGQLReviewThreadNode(data []byte, out *gqlReviewThreadNode, scratch *[]byte) error {
	*out = gqlReviewThreadNode{}
	return jsoncodec.DecodeObject(data, func(key, val []byte, dt jsonparser.ValueType) error {
		var err error
		switch string(key) {
		case "id":
			out.ID, err = jsoncodec.String(val, dt, scratch)
		case "path":
			out.Path, err = jsoncodec.String(val, dt, scratch)
		case "line":
			out.Line, err = jsoncodec.Int(val, dt)
		case "comments":
			if dt == jsonparser.Object {
				var conn gqlCommentsConn
				if cErr := decodeGQLCommentsConn(val, &conn, scratch); cErr != nil {
					return cErr
				}
				out.Comments.PageInfo = conn.PageInfo
				out.Comments.Nodes = conn.Nodes
			}
		}
		return err
	})
}

type gqlReviewThreadsConn struct {
	PageInfo gqlPageInfo
	Nodes    []gqlReviewThreadNode
}

func decodeGQLReviewThreadsConn(data []byte, out *gqlReviewThreadsConn, scratch *[]byte) error {
	*out = gqlReviewThreadsConn{}
	return jsoncodec.DecodeObject(data, func(key, val []byte, dt jsonparser.ValueType) error {
		switch string(key) {
		case "pageInfo":
			if dt == jsonparser.Object {
				return decodeGQLPageInfo(val, &out.PageInfo, scratch)
			}
		case "nodes":
			if dt == jsonparser.Null {
				return nil
			}
			if dt != jsonparser.Array {
				return fmt.Errorf("expected reviewThreads nodes array, got %s", dt)
			}
			return jsoncodec.DecodeArray(val, func(elem []byte, elemType jsonparser.ValueType) error {
				if elemType == jsonparser.Null {
					return nil
				}
				if elemType != jsonparser.Object {
					return fmt.Errorf("expected reviewThread node object, got %s", elemType)
				}
				var n gqlReviewThreadNode
				if err := decodeGQLReviewThreadNode(elem, &n, scratch); err != nil {
					return err
				}
				out.Nodes = append(out.Nodes, n)
				return nil
			})
		}
		return nil
	})
}

type gqlStringFieldConn struct {
	PageInfo gqlPageInfo
	Values   []string
}

func decodeGQLStringFieldConn(data []byte, fieldName string, out *gqlStringFieldConn, scratch *[]byte) error {
	*out = gqlStringFieldConn{}
	return jsoncodec.DecodeObject(data, func(key, val []byte, dt jsonparser.ValueType) error {
		switch string(key) {
		case "pageInfo":
			if dt == jsonparser.Object {
				return decodeGQLPageInfo(val, &out.PageInfo, scratch)
			}
		case "nodes":
			if dt == jsonparser.Null {
				return nil
			}
			if dt != jsonparser.Array {
				return fmt.Errorf("expected nodes array, got %s", dt)
			}
			return jsoncodec.DecodeArray(val, func(elem []byte, elemType jsonparser.ValueType) error {
				if elemType == jsonparser.Null {
					return nil
				}
				if elemType != jsonparser.Object {
					return fmt.Errorf("expected node object, got %s", elemType)
				}
				var s string
				if err := jsoncodec.DecodeObject(elem, func(k, v []byte, vdt jsonparser.ValueType) error {
					if string(k) == fieldName {
						var fErr error
						s, fErr = jsoncodec.String(v, vdt, scratch)
						return fErr
					}
					return nil
				}); err != nil {
					return err
				}
				out.Values = append(out.Values, s)
				return nil
			})
		}
		return nil
	})
}

type gqlWatermarkProbeResp struct {
	RateLimit           gqlRateLimit
	HasIssues           bool
	IssuesNodes         int
	HasLatestIssue      bool
	LatestIssueAt       time.Time
	HasPRs              bool
	PRsNodes            int
	HasLatestPR         bool
	LatestPRAt          time.Time
	LatestPRFingerprint string
	PRWindowSaturated   bool
}

type gqlWatermarkNodeMeta struct {
	updatedAt time.Time
	fp        string
}

func decodeGQLWatermarkConn(val []byte, capturePRMeta bool) (hasNodes bool, nodesCount int, hasLatest bool, latestAt time.Time, latestPRFP string, windowSaturated bool, err error) {
	var scratch []byte
	var prNodes []gqlWatermarkNodeMeta
	err = jsoncodec.DecodeObject(val, func(k, v []byte, dt jsonparser.ValueType) error {
		if string(k) != "nodes" {
			return nil
		}
		if dt == jsonparser.Null {
			return nil
		}
		if dt != jsonparser.Array {
			return fmt.Errorf("expected watermark nodes array, got %s", dt)
		}
		hasNodes = true
		return jsoncodec.DecodeArray(v, func(elem []byte, elemType jsonparser.ValueType) error {
			if elemType == jsonparser.Null {
				return nil
			}
			if elemType != jsonparser.Object {
				return fmt.Errorf("expected watermark node object, got %s", elemType)
			}
			nodesCount++
			var (
				nodeUpdatedAt time.Time
				id            string
				state         string
				isDraft       bool
				headRefOid    string
				baseRefOid    string
				headRefName   string
				baseRefName   string
			)
			if err := jsoncodec.DecodeObject(elem, func(nk, nv []byte, ndt jsonparser.ValueType) error {
				var fErr error
				switch string(nk) {
				case "updatedAt":
					nodeUpdatedAt, fErr = jsoncodec.DecodeTime(nv, ndt)
				case "id":
					if capturePRMeta {
						id, fErr = jsoncodec.String(nv, ndt, &scratch)
					}
				case "state":
					if capturePRMeta {
						state, fErr = jsoncodec.String(nv, ndt, &scratch)
					}
				case "isDraft":
					if capturePRMeta {
						isDraft, fErr = jsoncodec.Bool(nv, ndt)
					}
				case "headRefOid":
					if capturePRMeta {
						headRefOid, fErr = jsoncodec.String(nv, ndt, &scratch)
					}
				case "baseRefOid":
					if capturePRMeta {
						baseRefOid, fErr = jsoncodec.String(nv, ndt, &scratch)
					}
				case "headRefName":
					if capturePRMeta {
						headRefName, fErr = jsoncodec.String(nv, ndt, &scratch)
					}
				case "baseRefName":
					if capturePRMeta {
						baseRefName, fErr = jsoncodec.String(nv, ndt, &scratch)
					}
				}
				return fErr
			}); err != nil {
				return err
			}
			if !nodeUpdatedAt.IsZero() && (!hasLatest || nodeUpdatedAt.After(latestAt)) {
				hasLatest = true
				latestAt = nodeUpdatedAt
			}
			if capturePRMeta {
				prNodes = append(prNodes, gqlWatermarkNodeMeta{
					updatedAt: nodeUpdatedAt,
					fp:        formatPRProbeFingerprint(id, state, isDraft, headRefOid, baseRefOid, headRefName, baseRefName),
				})
			}
			return nil
		})
	})
	if err != nil {
		return hasNodes, nodesCount, hasLatest, latestAt, "", false, err
	}
	if capturePRMeta && len(prNodes) > 0 && hasLatest {
		cutoff := latestAt.Add(-time.Second)
		inWindow := 0
		fps := make([]string, 0, len(prNodes))
		for _, pn := range prNodes {
			if pn.updatedAt.IsZero() || pn.updatedAt.Before(cutoff) {
				continue
			}
			inWindow++
			if pn.fp != "" {
				fps = append(fps, pn.fp)
			}
		}
		if nodesCount >= watermarkProbePRLimit && inWindow >= watermarkProbePRLimit {
			windowSaturated = true
		}
		if len(fps) > 0 {
			sort.Strings(fps)
			latestPRFP = strings.Join(fps, "\n")
		}
	}
	return hasNodes, nodesCount, hasLatest, latestAt, latestPRFP, windowSaturated, nil
}

func decodeGQLWatermarkProbe(data []byte, out *gqlWatermarkProbeResp) error {
	*out = gqlWatermarkProbeResp{}
	return jsoncodec.DecodeObject(data, func(key, val []byte, dt jsonparser.ValueType) error {
		switch string(key) {
		case "rateLimit":
			if dt == jsonparser.Object {
				return decodeGQLRateLimit(val, &out.RateLimit)
			}
		case "repository":
			if dt != jsonparser.Object {
				return nil
			}
			return jsoncodec.DecodeObject(val, func(rk, rv []byte, rdt jsonparser.ValueType) error {
				if rdt != jsonparser.Object {
					return nil
				}
				switch string(rk) {
				case "issues":
					hasNodes, n, has, ts, _, _, err := decodeGQLWatermarkConn(rv, false)
					if err != nil {
						return err
					}
					out.HasIssues = hasNodes
					out.IssuesNodes = n
					out.HasLatestIssue = has
					out.LatestIssueAt = ts
				case "pullRequests":
					hasNodes, n, has, ts, fp, saturated, err := decodeGQLWatermarkConn(rv, true)
					if err != nil {
						return err
					}
					out.HasPRs = hasNodes
					out.PRsNodes = n
					out.HasLatestPR = has
					out.LatestPRAt = ts
					out.LatestPRFingerprint = fp
					out.PRWindowSaturated = saturated
				}
				return nil
			})
		}
		return nil
	})
}

type gqlIssueNode struct {
	ID        string
	Number    int
	Title     string
	Body      string
	State     string
	URL       string
	CreatedAt time.Time
	UpdatedAt time.Time
	Author    *gqlAuthor
	Labels    gqlStringFieldConn
	Comments  gqlCommentsConn
}

type gqlIssuesPageResp struct {
	RateLimit gqlRateLimit
	PageInfo  gqlPageInfo
	Nodes     []gqlIssueNode
}

func decodeGQLIssuesPage(data []byte, out *gqlIssuesPageResp) error {
	*out = gqlIssuesPageResp{}
	var scratch []byte
	return jsoncodec.DecodeObject(data, func(key, val []byte, dt jsonparser.ValueType) error {
		switch string(key) {
		case "rateLimit":
			if dt == jsonparser.Object {
				return decodeGQLRateLimit(val, &out.RateLimit)
			}
		case "repository":
			if dt != jsonparser.Object {
				return nil
			}
			return jsoncodec.DecodeObject(val, func(rk, rv []byte, rdt jsonparser.ValueType) error {
				if string(rk) != "issues" || rdt != jsonparser.Object {
					return nil
				}
				return jsoncodec.DecodeObject(rv, func(ik, iv []byte, idt jsonparser.ValueType) error {
					switch string(ik) {
					case "pageInfo":
						if idt == jsonparser.Object {
							return decodeGQLPageInfo(iv, &out.PageInfo, &scratch)
						}
					case "nodes":
						if idt == jsonparser.Null {
							return nil
						}
						if idt != jsonparser.Array {
							return fmt.Errorf("expected issues nodes array, got %s", idt)
						}
						return jsoncodec.DecodeArray(iv, func(elem []byte, elemType jsonparser.ValueType) error {
							if elemType == jsonparser.Null {
								return nil
							}
							if elemType != jsonparser.Object {
								return fmt.Errorf("expected issue node object, got %s", elemType)
							}
							var n gqlIssueNode
							if err := jsoncodec.DecodeObject(elem, func(nk, nv []byte, ndt jsonparser.ValueType) error {
								var fErr error
								switch string(nk) {
								case "id":
									n.ID, fErr = jsoncodec.String(nv, ndt, &scratch)
								case "number":
									n.Number, fErr = jsoncodec.Int(nv, ndt)
								case "title":
									n.Title, fErr = jsoncodec.String(nv, ndt, &scratch)
								case "body":
									n.Body, fErr = jsoncodec.String(nv, ndt, &scratch)
								case "state":
									n.State, fErr = jsoncodec.String(nv, ndt, &scratch)
								case "url":
									n.URL, fErr = jsoncodec.String(nv, ndt, &scratch)
								case "createdAt":
									n.CreatedAt, fErr = jsoncodec.DecodeTime(nv, ndt)
								case "updatedAt":
									n.UpdatedAt, fErr = jsoncodec.DecodeTime(nv, ndt)
								case "author":
									n.Author, fErr = decodeGQLAuthor(nv, ndt, &scratch)
								case "labels":
									if ndt == jsonparser.Object {
										fErr = decodeGQLStringFieldConn(nv, "name", &n.Labels, &scratch)
									}
								case "comments":
									if ndt == jsonparser.Object {
										fErr = decodeGQLCommentsConn(nv, &n.Comments, &scratch)
									}
								}
								return fErr
							}); err != nil {
								return err
							}
							out.Nodes = append(out.Nodes, n)
							return nil
						})
					}
					return nil
				})
			})
		}
		return nil
	})
}

type gqlPRNode struct {
	ID            string
	Number        int
	Title         string
	Body          string
	State         string
	IsDraft       bool
	HeadRefOid    string
	BaseRefOid    string
	HeadRefName   string
	BaseRefName   string
	URL           string
	CreatedAt     time.Time
	UpdatedAt     time.Time
	MergedAt      *time.Time
	Author        *gqlAuthor
	Labels        gqlStringFieldConn
	Files         gqlStringFieldConn
	Comments      gqlCommentsConn
	Reviews       gqlReviewsConn
	ReviewThreads gqlReviewThreadsConn
}

type gqlPRsPageResp struct {
	RateLimit gqlRateLimit
	PageInfo  gqlPageInfo
	Nodes     []gqlPRNode
}

func decodeGQLPRsPage(data []byte, out *gqlPRsPageResp) error {
	*out = gqlPRsPageResp{}
	var scratch []byte
	return jsoncodec.DecodeObject(data, func(key, val []byte, dt jsonparser.ValueType) error {
		switch string(key) {
		case "rateLimit":
			if dt == jsonparser.Object {
				return decodeGQLRateLimit(val, &out.RateLimit)
			}
		case "repository":
			if dt != jsonparser.Object {
				return nil
			}
			return jsoncodec.DecodeObject(val, func(rk, rv []byte, rdt jsonparser.ValueType) error {
				if string(rk) != "pullRequests" || rdt != jsonparser.Object {
					return nil
				}
				return jsoncodec.DecodeObject(rv, func(pk, pv []byte, pdt jsonparser.ValueType) error {
					switch string(pk) {
					case "pageInfo":
						if pdt == jsonparser.Object {
							return decodeGQLPageInfo(pv, &out.PageInfo, &scratch)
						}
					case "nodes":
						if pdt == jsonparser.Null {
							return nil
						}
						if pdt != jsonparser.Array {
							return fmt.Errorf("expected pullRequests nodes array, got %s", pdt)
						}
						return jsoncodec.DecodeArray(pv, func(elem []byte, elemType jsonparser.ValueType) error {
							if elemType == jsonparser.Null {
								return nil
							}
							if elemType != jsonparser.Object {
								return fmt.Errorf("expected pr node object, got %s", elemType)
							}
							var n gqlPRNode
							if err := jsoncodec.DecodeObject(elem, func(nk, nv []byte, ndt jsonparser.ValueType) error {
								var fErr error
								switch string(nk) {
								case "id":
									n.ID, fErr = jsoncodec.String(nv, ndt, &scratch)
								case "number":
									n.Number, fErr = jsoncodec.Int(nv, ndt)
								case "title":
									n.Title, fErr = jsoncodec.String(nv, ndt, &scratch)
								case "body":
									n.Body, fErr = jsoncodec.String(nv, ndt, &scratch)
								case "state":
									n.State, fErr = jsoncodec.String(nv, ndt, &scratch)
								case "isDraft":
									n.IsDraft, fErr = jsoncodec.Bool(nv, ndt)
								case "headRefOid":
									n.HeadRefOid, fErr = jsoncodec.String(nv, ndt, &scratch)
								case "baseRefOid":
									n.BaseRefOid, fErr = jsoncodec.String(nv, ndt, &scratch)
								case "headRefName":
									n.HeadRefName, fErr = jsoncodec.String(nv, ndt, &scratch)
								case "baseRefName":
									n.BaseRefName, fErr = jsoncodec.String(nv, ndt, &scratch)
								case "url":
									n.URL, fErr = jsoncodec.String(nv, ndt, &scratch)
								case "createdAt":
									n.CreatedAt, fErr = jsoncodec.DecodeTime(nv, ndt)
								case "updatedAt":
									n.UpdatedAt, fErr = jsoncodec.DecodeTime(nv, ndt)
								case "mergedAt":
									n.MergedAt, fErr = jsoncodec.DecodeTimePtr(nv, ndt)
								case "author":
									n.Author, fErr = decodeGQLAuthor(nv, ndt, &scratch)
								case "labels":
									if ndt == jsonparser.Object {
										fErr = decodeGQLStringFieldConn(nv, "name", &n.Labels, &scratch)
									}
								case "files":
									if ndt == jsonparser.Object {
										fErr = decodeGQLStringFieldConn(nv, "path", &n.Files, &scratch)
									}
								case "comments":
									if ndt == jsonparser.Object {
										fErr = decodeGQLCommentsConn(nv, &n.Comments, &scratch)
									}
								case "reviews":
									if ndt == jsonparser.Object {
										fErr = decodeGQLReviewsConn(nv, &n.Reviews, &scratch)
									}
								case "reviewThreads":
									if ndt == jsonparser.Object {
										fErr = decodeGQLReviewThreadsConn(nv, &n.ReviewThreads, &scratch)
									}
								}
								return fErr
							}); err != nil {
								return err
							}
							out.Nodes = append(out.Nodes, n)
							return nil
						})
					}
					return nil
				})
			})
		}
		return nil
	})
}

func decodeGQLNodeComments(data []byte, rl *gqlRateLimit, conn *gqlCommentsConn) error {
	*rl = gqlRateLimit{}
	*conn = gqlCommentsConn{}
	var scratch []byte
	return jsoncodec.DecodeObject(data, func(key, val []byte, dt jsonparser.ValueType) error {
		switch string(key) {
		case "rateLimit":
			if dt == jsonparser.Object {
				return decodeGQLRateLimit(val, rl)
			}
		case "node":
			if dt != jsonparser.Object {
				return nil
			}
			return jsoncodec.DecodeObject(val, func(nk, nv []byte, ndt jsonparser.ValueType) error {
				if string(nk) == "comments" && ndt == jsonparser.Object {
					return decodeGQLCommentsConn(nv, conn, &scratch)
				}
				return nil
			})
		}
		return nil
	})
}

func decodeGQLNodeStringFieldConn(data []byte, connKey, fieldName string, rl *gqlRateLimit, conn *gqlStringFieldConn) error {
	*rl = gqlRateLimit{}
	*conn = gqlStringFieldConn{}
	var scratch []byte
	return jsoncodec.DecodeObject(data, func(key, val []byte, dt jsonparser.ValueType) error {
		switch string(key) {
		case "rateLimit":
			if dt == jsonparser.Object {
				return decodeGQLRateLimit(val, rl)
			}
		case "node":
			if dt != jsonparser.Object {
				return nil
			}
			return jsoncodec.DecodeObject(val, func(nk, nv []byte, ndt jsonparser.ValueType) error {
				if string(nk) == connKey && ndt == jsonparser.Object {
					return decodeGQLStringFieldConn(nv, fieldName, conn, &scratch)
				}
				return nil
			})
		}
		return nil
	})
}

func decodeGQLNodeReviews(data []byte, rl *gqlRateLimit, conn *gqlReviewsConn) error {
	*rl = gqlRateLimit{}
	*conn = gqlReviewsConn{}
	var scratch []byte
	return jsoncodec.DecodeObject(data, func(key, val []byte, dt jsonparser.ValueType) error {
		switch string(key) {
		case "rateLimit":
			if dt == jsonparser.Object {
				return decodeGQLRateLimit(val, rl)
			}
		case "node":
			if dt != jsonparser.Object {
				return nil
			}
			return jsoncodec.DecodeObject(val, func(nk, nv []byte, ndt jsonparser.ValueType) error {
				if string(nk) == "reviews" && ndt == jsonparser.Object {
					return decodeGQLReviewsConn(nv, conn, &scratch)
				}
				return nil
			})
		}
		return nil
	})
}

func decodeGQLNodeReviewThreads(data []byte, rl *gqlRateLimit, conn *gqlReviewThreadsConn) error {
	*rl = gqlRateLimit{}
	*conn = gqlReviewThreadsConn{}
	var scratch []byte
	return jsoncodec.DecodeObject(data, func(key, val []byte, dt jsonparser.ValueType) error {
		switch string(key) {
		case "rateLimit":
			if dt == jsonparser.Object {
				return decodeGQLRateLimit(val, rl)
			}
		case "node":
			if dt != jsonparser.Object {
				return nil
			}
			return jsoncodec.DecodeObject(val, func(nk, nv []byte, ndt jsonparser.ValueType) error {
				if string(nk) == "reviewThreads" && ndt == jsonparser.Object {
					return decodeGQLReviewThreadsConn(nv, conn, &scratch)
				}
				return nil
			})
		}
		return nil
	})
}

func decodeGitHubComment(data []byte, cm *GitHubComment, scratch *[]byte) error {
	*cm = GitHubComment{}
	return jsoncodec.DecodeObject(data, func(key, val []byte, dt jsonparser.ValueType) error {
		var err error
		switch string(key) {
		case "id":
			cm.ID, err = jsoncodec.String(val, dt, scratch)
		case "comment_kind":
			cm.CommentKind, err = jsoncodec.String(val, dt, scratch)
		case "author":
			cm.Author, err = jsoncodec.String(val, dt, scratch)
		case "author_is_bot":
			cm.AuthorIsBot, err = jsoncodec.Bool(val, dt)
		case "body":
			cm.Body, err = jsoncodec.String(val, dt, scratch)
		case "state":
			cm.State, err = jsoncodec.String(val, dt, scratch)
		case "review_path":
			cm.ReviewPath, err = jsoncodec.String(val, dt, scratch)
		case "review_line":
			cm.ReviewLine, err = jsoncodec.Int(val, dt)
		case "url":
			cm.URL, err = jsoncodec.String(val, dt, scratch)
		case "created_at":
			cm.CreatedAt, err = jsoncodec.DecodeTime(val, dt)
		case "updated_at":
			cm.UpdatedAt, err = jsoncodec.DecodeTime(val, dt)
		}
		return err
	})
}

func decodeGitHubItem(data []byte, it *GitHubItem) error {
	*it = GitHubItem{}
	var scratch []byte
	return jsoncodec.DecodeObject(data, func(key, val []byte, dt jsonparser.ValueType) error {
		var err error
		switch string(key) {
		case "kind":
			it.Kind, err = jsoncodec.String(val, dt, &scratch)
		case "node_id":
			it.NodeID, err = jsoncodec.String(val, dt, &scratch)
		case "number":
			it.Number, err = jsoncodec.Int(val, dt)
		case "title":
			it.Title, err = jsoncodec.String(val, dt, &scratch)
		case "body":
			it.Body, err = jsoncodec.String(val, dt, &scratch)
		case "state":
			it.State, err = jsoncodec.String(val, dt, &scratch)
		case "is_draft":
			it.IsDraft, err = jsoncodec.Bool(val, dt)
		case "head_sha":
			it.HeadSHA, err = jsoncodec.String(val, dt, &scratch)
		case "base_sha":
			it.BaseSHA, err = jsoncodec.String(val, dt, &scratch)
		case "head_ref_name":
			it.HeadRefName, err = jsoncodec.String(val, dt, &scratch)
		case "base_ref_name":
			it.BaseRefName, err = jsoncodec.String(val, dt, &scratch)
		case "author":
			it.Author, err = jsoncodec.String(val, dt, &scratch)
		case "author_is_bot":
			it.AuthorIsBot, err = jsoncodec.Bool(val, dt)
		case "url":
			it.URL, err = jsoncodec.String(val, dt, &scratch)
		case "labels":
			it.Labels, err = jsoncodec.StringSlice(val, dt, &scratch)
		case "files_changed":
			it.FilesChanged, err = jsoncodec.StringSlice(val, dt, &scratch)
		case "created_at":
			it.CreatedAt, err = jsoncodec.DecodeTime(val, dt)
		case "updated_at":
			it.UpdatedAt, err = jsoncodec.DecodeTime(val, dt)
		case "merged_at":
			it.MergedAt, err = jsoncodec.DecodeTimePtr(val, dt)
		case "comments":
			if dt == jsonparser.Null {
				it.Comments = nil
			} else if dt != jsonparser.Array {
				err = fmt.Errorf("expected comments array, got %s", dt)
			} else {
				err = jsoncodec.DecodeArray(val, func(elem []byte, elemType jsonparser.ValueType) error {
					if elemType != jsonparser.Object {
						return fmt.Errorf("expected comment object, got %s", elemType)
					}
					var cm GitHubComment
					if cErr := decodeGitHubComment(elem, &cm, &scratch); cErr != nil {
						return cErr
					}
					it.Comments = append(it.Comments, cm)
					return nil
				})
			}
		}
		return err
	})
}

// DecodeRepoFileMeta decodes a persisted RepoFileMeta JSON document using buger/jsonparser.
func DecodeRepoFileMeta(data []byte, m *RepoFileMeta) error {
	return decodeRepoFileMeta(data, m)
}

func decodeRepoFileMeta(data []byte, m *RepoFileMeta) error {
	*m = RepoFileMeta{}
	var scratch []byte
	return jsoncodec.DecodeObject(data, func(key, val []byte, dt jsonparser.ValueType) error {
		var err error
		switch string(key) {
		case "path":
			m.Path, err = jsoncodec.String(val, dt, &scratch)
		case "sha256":
			m.SHA256, err = jsoncodec.String(val, dt, &scratch)
		case "size_bytes":
			m.SizeBytes, err = jsoncodec.Int64(val, dt)
		case "chunk_count":
			m.ChunkCount, err = jsoncodec.Int(val, dt)
		case "ext":
			m.Ext, err = jsoncodec.String(val, dt, &scratch)
		case "lang":
			m.Lang, err = jsoncodec.String(val, dt, &scratch)
		case "top_dir":
			m.TopDir, err = jsoncodec.String(val, dt, &scratch)
		case "sub_dir":
			m.SubDir, err = jsoncodec.String(val, dt, &scratch)
		case "updated_at":
			m.UpdatedAt, err = jsoncodec.Int64(val, dt)
		case "indexed_at":
			m.IndexedAt, err = jsoncodec.DecodeTime(val, dt)
		case "skipped_reason":
			m.SkippedReason, err = jsoncodec.String(val, dt, &scratch)
		case "embed_fingerprint":
			m.EmbedFingerprint, err = jsoncodec.String(val, dt, &scratch)
		case "chunk_config":
			m.ChunkConfig, err = jsoncodec.String(val, dt, &scratch)
		case "symbols_version":
			m.SymbolsVersion, err = jsoncodec.String(val, dt, &scratch)
		case "symbol_count":
			m.SymbolCount, err = jsoncodec.Int(val, dt)
		case "edges_version":
			m.EdgesVersion, err = jsoncodec.String(val, dt, &scratch)
		case "edge_count":
			m.EdgeCount, err = jsoncodec.Int(val, dt)
		case "contracts_version":
			m.ContractsVersion, err = jsoncodec.String(val, dt, &scratch)
		case "contract_count":
			m.ContractCount, err = jsoncodec.Int(val, dt)
		case "doc_title":
			m.DocTitle, err = jsoncodec.String(val, dt, &scratch)
		case "doc_author":
			m.DocAuthor, err = jsoncodec.String(val, dt, &scratch)
		case "page_count":
			m.PageCount, err = jsoncodec.Int(val, dt)
		case "extractor_version":
			m.ExtractorVersion, err = jsoncodec.String(val, dt, &scratch)
		case "extract_config_fingerprint":
			m.ExtractConfigFingerprint, err = jsoncodec.String(val, dt, &scratch)
		case "extraction_quality":
			m.ExtractionQuality, err = jsoncodec.String(val, dt, &scratch)
		case "complex_page_count":
			m.ComplexPageCount, err = jsoncodec.Int(val, dt)
		case "ocr_read_pages":
			m.OCRReadPages, err = jsoncodec.Int(val, dt)
		case "ocr_failed_pages":
			m.OCRFailedPages, err = jsoncodec.Int(val, dt)
		case "retry_key":
			m.RetryKey, err = jsoncodec.String(val, dt, &scratch)
		case "retry_attempts":
			m.RetryAttempts, err = jsoncodec.Int(val, dt)
		case "retry_at":
			m.RetryAt, err = jsoncodec.Int64(val, dt)
		case "retry_deferred":
			m.RetryDeferred, err = jsoncodec.Bool(val, dt)
		case "outline_count":
			m.OutlineCount, err = jsoncodec.Int(val, dt)
		case "doc_citations_version":
			m.DocCitationsVersion, err = jsoncodec.String(val, dt, &scratch)
		case "doc_edge_count":
			m.DocEdgeCount, err = jsoncodec.Int(val, dt)
		case "okf_version":
			m.OKFVersion, err = jsoncodec.String(val, dt, &scratch)
		case "okf_bundle_context":
			m.OKFBundleContext, err = jsoncodec.String(val, dt, &scratch)
		}
		return err
	})
}
