package mem0api

import (
	"errors"
	"net/http"
	"net/url"
	"strings"

	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

const (
	apiPrefix          = "/api/v1/mem0/"
	maxDefaultBodySize = 8 << 20  // 8 MiB
	maxUpsertBodySize  = 64 << 20 // 64 MiB for bulk vector batches
)

// Handler serves the opt-in /api/v1/mem0/* HTTP gateway backed by Service.
type Handler struct {
	svc *Service
}

// NewHandler creates a mem0 HTTP handler backed by st.
func NewHandler(st *store.Store) (*Handler, error) {
	svc, err := NewService(st)
	if err != nil {
		return nil, err
	}
	return &Handler{svc: svc}, nil
}

// NewHandlerWithService wraps an existing Service.
func NewHandlerWithService(svc *Service) *Handler {
	return &Handler{svc: svc}
}

// Service returns the underlying mem0 Service.
func (h *Handler) Service() *Service {
	if h == nil {
		return nil
	}
	return h.svc
}

// ServeHTTP dispatches all /api/v1/mem0/* requests.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if h == nil || h.svc == nil {
		writeError(w, http.StatusServiceUnavailable, "mem0 api unavailable")
		return
	}
	escaped := r.URL.EscapedPath()
	if !strings.HasPrefix(escaped, apiPrefix) {
		http.NotFound(w, r)
		return
	}
	rel := strings.TrimPrefix(escaped, apiPrefix)
	rel = strings.TrimRight(rel, "/")
	if rel == "" {
		http.NotFound(w, r)
		return
	}
	parts := strings.Split(rel, "/")
	for i := range parts {
		if unesc, err := url.PathUnescape(parts[i]); err == nil {
			parts[i] = unesc
		}
	}

	switch parts[0] {
	case "collections":
		h.handleCollections(w, r, parts[1:])
	case "graph":
		h.handleGraph(w, r, parts[1:])
	default:
		http.NotFound(w, r)
	}
}

func (h *Handler) handleCollections(w http.ResponseWriter, r *http.Request, rest []string) {
	switch len(rest) {
	case 0:
		switch r.Method {
		case http.MethodGet:
			names, err := h.svc.ListCollections(r.Context())
			if err != nil {
				writeServiceError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"collections": names})
		case http.MethodPost:
			body, err := readBody(r, maxDefaultBodySize)
			if err != nil {
				writeError(w, http.StatusBadRequest, err.Error())
				return
			}
			req, err := decodeCreateCollectionRequest(body)
			if err != nil {
				writeError(w, http.StatusBadRequest, err.Error())
				return
			}
			info, err := h.svc.CreateCollection(r.Context(), req)
			if err != nil {
				writeServiceError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, info)
		default:
			writeMethodNotAllowed(w)
		}

	case 1:
		col := rest[0]
		switch r.Method {
		case http.MethodGet:
			info, err := h.svc.GetCollectionInfo(r.Context(), col)
			if err != nil {
				writeServiceError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, info)
		case http.MethodDelete:
			if err := h.svc.DeleteCollection(r.Context(), col); err != nil {
				writeServiceError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"deleted": true, "name": col})
		default:
			writeMethodNotAllowed(w)
		}

	case 2:
		col, action := rest[0], rest[1]
		if r.Method != http.MethodPost {
			writeMethodNotAllowed(w)
			return
		}
		switch action {
		case "reset":
			info, err := h.svc.ResetCollection(r.Context(), col)
			if err != nil {
				writeServiceError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, info)
		case "upsert":
			body, err := readBody(r, maxUpsertBodySize)
			if err != nil {
				writeError(w, http.StatusBadRequest, err.Error())
				return
			}
			req, err := decodeUpsertPointsRequest(body)
			if err != nil {
				writeError(w, http.StatusBadRequest, err.Error())
				return
			}
			ids, err := h.svc.UpsertPoints(r.Context(), col, req.Points)
			if err != nil {
				writeServiceError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"upserted": len(ids), "ids": ids})
		case "search":
			body, err := readBody(r, maxDefaultBodySize)
			if err != nil {
				writeError(w, http.StatusBadRequest, err.Error())
				return
			}
			req, err := decodeSearchPointsRequest(body)
			if err != nil {
				writeError(w, http.StatusBadRequest, err.Error())
				return
			}
			results, err := h.svc.SearchPoints(r.Context(), col, req)
			if err != nil {
				writeServiceError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"results": results})
		case "list":
			body, err := readBody(r, maxDefaultBodySize)
			if err != nil {
				writeError(w, http.StatusBadRequest, err.Error())
				return
			}
			req, err := decodeListPointsRequest(body)
			if err != nil {
				writeError(w, http.StatusBadRequest, err.Error())
				return
			}
			results, err := h.svc.ListPoints(r.Context(), col, req)
			if err != nil {
				writeServiceError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"results": results})
		default:
			http.NotFound(w, r)
		}

	case 3:
		col, sub, id := rest[0], rest[1], rest[2]
		if sub != "points" {
			http.NotFound(w, r)
			return
		}
		switch r.Method {
		case http.MethodGet:
			pt, err := h.svc.GetPoint(r.Context(), col, id)
			if err != nil {
				writeServiceError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, pt)
		case http.MethodPut:
			body, err := readBody(r, maxDefaultBodySize)
			if err != nil {
				writeError(w, http.StatusBadRequest, err.Error())
				return
			}
			req, err := decodeUpdatePointRequest(body)
			if err != nil {
				writeError(w, http.StatusBadRequest, err.Error())
				return
			}
			pt, err := h.svc.UpdatePoint(r.Context(), col, id, req)
			if err != nil {
				writeServiceError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, pt)
		case http.MethodDelete:
			deleted, err := h.svc.DeletePoint(r.Context(), col, id)
			if err != nil {
				writeServiceError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"deleted": deleted, "id": id})
		default:
			writeMethodNotAllowed(w)
		}

	default:
		http.NotFound(w, r)
	}
}

func (h *Handler) handleGraph(w http.ResponseWriter, r *http.Request, rest []string) {
	if len(rest) != 1 {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodPost {
		writeMethodNotAllowed(w)
		return
	}
	switch rest[0] {
	case "add":
		body, err := readBody(r, maxUpsertBodySize)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		req, err := decodeGraphAddRequest(body)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		added, err := h.svc.GraphAdd(r.Context(), req)
		if err != nil {
			writeServiceError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"added": len(added), "relations": added})
	case "search":
		body, err := readBody(r, maxDefaultBodySize)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		req, err := decodeGraphSearchRequest(body)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		rels, err := h.svc.GraphSearch(r.Context(), req)
		if err != nil {
			writeServiceError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"relations": rels})
	case "get_all":
		body, err := readBody(r, maxDefaultBodySize)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		req, err := decodeGraphGetAllRequest(body)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		rels, err := h.svc.GraphGetAll(r.Context(), req)
		if err != nil {
			writeServiceError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"relations": rels})
	case "delete_all":
		body, err := readBody(r, maxDefaultBodySize)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		req, err := decodeGraphDeleteAllRequest(body)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		deleted, err := h.svc.GraphDeleteAll(r.Context(), req)
		if err != nil {
			writeServiceError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"deleted": deleted})
	default:
		http.NotFound(w, r)
	}
}

func readBody(r *http.Request, limit int64) ([]byte, error) {
	if r.Body == nil {
		return nil, nil
	}
	defer r.Body.Close()
	return jsoncodec.ReadAllAndTrim(r.Body, limit)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = jsoncodec.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]any{"error": msg})
}

func writeMethodNotAllowed(w http.ResponseWriter) {
	writeError(w, http.StatusMethodNotAllowed, "method not allowed")
}

func writeServiceError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, ErrNotFound):
		writeError(w, http.StatusNotFound, err.Error())
	case errors.Is(err, ErrInvalidInput):
		writeError(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, ErrConflict):
		writeError(w, http.StatusConflict, err.Error())
	case errors.Is(err, ErrReadOnly):
		writeError(w, http.StatusForbidden, err.Error())
	default:
		writeError(w, http.StatusInternalServerError, err.Error())
	}
}
