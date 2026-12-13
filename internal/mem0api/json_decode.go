package mem0api

import (
	"fmt"
	"strings"

	"github.com/buger/jsonparser"

	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
)

// CollectionRecord is stored inside the native mem0_collections TreeDB collection.
type CollectionRecord struct {
	Name        string `json:"name"`
	StorageName string `json:"storage_name"`
	VectorSize  int    `json:"vector_size"`
	Metric      string `json:"metric"`
	CreatedAt   int64  `json:"created_at"`
	UpdatedAt   int64  `json:"updated_at"`
}

// CollectionInfo is returned by GET /api/v1/mem0/collections/{col} and POST /api/v1/mem0/collections.
type CollectionInfo struct {
	Name        string `json:"name"`
	VectorSize  int    `json:"vector_size"`
	Metric      string `json:"metric"`
	PointsCount int    `json:"points_count"`
}

// CreateCollectionRequest is the body for POST /api/v1/mem0/collections.
type CreateCollectionRequest struct {
	Name       string `json:"name"`
	VectorSize int    `json:"vector_size"`
	Metric     string `json:"metric,omitempty"`
}

// PointInput represents one vector point in an upsert or update request.
type PointInput struct {
	ID      string         `json:"id"`
	Vector  []float32      `json:"vector"`
	Payload map[string]any `json:"payload,omitempty"`
}

// UpsertPointsRequest is the body for POST /api/v1/mem0/collections/{col}/upsert.
type UpsertPointsRequest struct {
	Points []PointInput `json:"points"`
}

// UpdatePointRequest is the body for PUT /api/v1/mem0/collections/{col}/points/{id}.
type UpdatePointRequest struct {
	Vector     []float32      `json:"vector,omitempty"`
	HasVector  bool           `json:"-"`
	Payload    map[string]any `json:"payload,omitempty"`
	HasPayload bool           `json:"-"`
}

// SearchPointsRequest is the body for POST /api/v1/mem0/collections/{col}/search.
type SearchPointsRequest struct {
	Vector  []float32      `json:"vector"`
	Limit   int            `json:"limit,omitempty"`
	Filters map[string]any `json:"filters,omitempty"`
}

// ListPointsRequest is the body for POST /api/v1/mem0/collections/{col}/list.
type ListPointsRequest struct {
	Filters map[string]any `json:"filters,omitempty"`
	Limit   int            `json:"limit,omitempty"`
}

// PointResult is returned by get/list/search endpoints.
type PointResult struct {
	ID      string         `json:"id"`
	Score   *float64       `json:"score,omitempty"`
	Payload map[string]any `json:"payload"`
}

// PointDocument is the persisted JSON document stored in mem0_vec_<safeName>.
type PointDocument struct {
	ID        string         `json:"id"`
	ScopeKey  string         `json:"scope_key,omitempty"`
	UserID    string         `json:"user_id,omitempty"`
	AgentID   string         `json:"agent_id,omitempty"`
	RunID     string         `json:"run_id,omitempty"`
	ActorID   string         `json:"actor_id,omitempty"`
	Payload   map[string]any `json:"payload,omitempty"`
	Embedding []float32      `json:"embedding"`
	UpdatedAt int64          `json:"updated_at"`
}

// GraphRelation is one directed relation triple for mem0 graph endpoints.
type GraphRelation struct {
	Source          string `json:"source"`
	Relationship    string `json:"relationship"`
	Destination     string `json:"destination"`
	SourceType      string `json:"source_type,omitempty"`
	DestinationType string `json:"destination_type,omitempty"`
}

// GraphAddRequest is the body for POST /api/v1/mem0/graph/add.
type GraphAddRequest struct {
	Filters   map[string]any  `json:"filters,omitempty"`
	Relations []GraphRelation `json:"relations"`
}

// GraphSearchRequest is the body for POST /api/v1/mem0/graph/search.
type GraphSearchRequest struct {
	Filters  map[string]any `json:"filters,omitempty"`
	Query    string         `json:"query,omitempty"`
	Entities []string       `json:"entities,omitempty"`
	Limit    int            `json:"limit,omitempty"`
}

// GraphGetAllRequest is the body for POST /api/v1/mem0/graph/get_all.
type GraphGetAllRequest struct {
	Filters map[string]any `json:"filters,omitempty"`
	Limit   int            `json:"limit,omitempty"`
}

// GraphDeleteAllRequest is the body for POST /api/v1/mem0/graph/delete_all.
type GraphDeleteAllRequest struct {
	Filters map[string]any `json:"filters,omitempty"`
}

// GraphEdgeDocument is the persisted JSON document stored in mem0_graph_edges.
type GraphEdgeDocument struct {
	ID               string            `json:"id"`
	Scope            string            `json:"scope"`
	UserID           string            `json:"user_id,omitempty"`
	AgentID          string            `json:"agent_id,omitempty"`
	RunID            string            `json:"run_id,omitempty"`
	Filters          map[string]string `json:"filters,omitempty"`
	Source           string            `json:"source"`
	SourceLower      string            `json:"source_lower"`
	SourceType       string            `json:"source_type,omitempty"`
	Relationship     string            `json:"relationship"`
	Destination      string            `json:"destination"`
	DestinationLower string            `json:"destination_lower"`
	DestinationType  string            `json:"destination_type,omitempty"`
	ScopeSource      string            `json:"scope_source"`
	ScopeDestination string            `json:"scope_destination"`
	CreatedAt        int64             `json:"created_at"`
	UpdatedAt        int64             `json:"updated_at"`
}

func decodeCollectionRecord(data []byte) (CollectionRecord, error) {
	var rec CollectionRecord
	var scratch []byte
	err := jsoncodec.DecodeObject(data, func(key, value []byte, dt jsonparser.ValueType) error {
		switch string(key) {
		case "name":
			s, err := jsoncodec.String(value, dt, &scratch)
			if err != nil {
				return err
			}
			rec.Name = s
		case "storage_name":
			s, err := jsoncodec.String(value, dt, &scratch)
			if err != nil {
				return err
			}
			rec.StorageName = s
		case "vector_size":
			n, err := jsoncodec.Int(value, dt)
			if err != nil {
				return err
			}
			rec.VectorSize = n
		case "metric":
			s, err := jsoncodec.String(value, dt, &scratch)
			if err != nil {
				return err
			}
			rec.Metric = s
		case "created_at":
			n, err := jsoncodec.Int64(value, dt)
			if err != nil {
				return err
			}
			rec.CreatedAt = n
		case "updated_at":
			n, err := jsoncodec.Int64(value, dt)
			if err != nil {
				return err
			}
			rec.UpdatedAt = n
		}
		return nil
	})
	return rec, err
}

func decodeCreateCollectionRequest(data []byte) (CreateCollectionRequest, error) {
	var req CreateCollectionRequest
	var scratch []byte
	err := jsoncodec.DecodeObject(data, func(key, value []byte, dt jsonparser.ValueType) error {
		switch string(key) {
		case "name":
			s, err := jsoncodec.String(value, dt, &scratch)
			if err != nil {
				return err
			}
			req.Name = s
		case "vector_size":
			n, err := jsoncodec.Int(value, dt)
			if err != nil {
				return err
			}
			req.VectorSize = n
		case "metric":
			s, err := jsoncodec.String(value, dt, &scratch)
			if err != nil {
				return err
			}
			req.Metric = s
		}
		return nil
	})
	return req, err
}

func decodePointInput(data []byte) (PointInput, error) {
	var pt PointInput
	var scratch []byte
	err := jsoncodec.DecodeObject(data, func(key, value []byte, dt jsonparser.ValueType) error {
		switch string(key) {
		case "id":
			if dt == jsonparser.Null {
				return nil
			}
			s, err := jsoncodec.String(value, dt, &scratch)
			if err != nil {
				return err
			}
			pt.ID = s
		case "vector":
			vec, err := jsoncodec.Float32Slice(value, dt)
			if err != nil {
				return err
			}
			pt.Vector = vec
		case "payload":
			if dt == jsonparser.Null {
				return nil
			}
			m, err := jsoncodec.DecodeMapValue(value, dt)
			if err != nil {
				return err
			}
			pt.Payload = m
		}
		return nil
	})
	return pt, err
}

func decodeUpsertPointsRequest(data []byte) (UpsertPointsRequest, error) {
	var req UpsertPointsRequest
	err := jsoncodec.DecodeObject(data, func(key, value []byte, dt jsonparser.ValueType) error {
		if string(key) == "points" {
			if dt == jsonparser.Null {
				return nil
			}
			if dt != jsonparser.Array {
				return fmt.Errorf("points must be an array")
			}
			return jsoncodec.DecodeArray(value, func(item []byte, itemType jsonparser.ValueType) error {
				if itemType != jsonparser.Object {
					return fmt.Errorf("point entry must be an object")
				}
				pt, err := decodePointInput(item)
				if err != nil {
					return err
				}
				req.Points = append(req.Points, pt)
				return nil
			})
		}
		return nil
	})
	return req, err
}

func decodeUpdatePointRequest(data []byte) (UpdatePointRequest, error) {
	var req UpdatePointRequest
	err := jsoncodec.DecodeObject(data, func(key, value []byte, dt jsonparser.ValueType) error {
		switch string(key) {
		case "vector":
			if dt == jsonparser.Null {
				return nil
			}
			vec, err := jsoncodec.Float32Slice(value, dt)
			if err != nil {
				return err
			}
			req.Vector = vec
			req.HasVector = true
		case "payload":
			if dt == jsonparser.Null {
				return nil
			}
			m, err := jsoncodec.DecodeMapValue(value, dt)
			if err != nil {
				return err
			}
			req.Payload = m
			req.HasPayload = true
		}
		return nil
	})
	return req, err
}

func decodeSearchPointsRequest(data []byte) (SearchPointsRequest, error) {
	var req SearchPointsRequest
	err := jsoncodec.DecodeObject(data, func(key, value []byte, dt jsonparser.ValueType) error {
		switch string(key) {
		case "vector":
			vec, err := jsoncodec.Float32Slice(value, dt)
			if err != nil {
				return err
			}
			req.Vector = vec
		case "limit":
			if dt == jsonparser.Null {
				return nil
			}
			n, err := jsoncodec.Int(value, dt)
			if err != nil {
				return err
			}
			req.Limit = n
		case "filters":
			if dt == jsonparser.Null {
				return nil
			}
			m, err := jsoncodec.DecodeMapValue(value, dt)
			if err != nil {
				return err
			}
			req.Filters = m
		}
		return nil
	})
	return req, err
}

func decodeListPointsRequest(data []byte) (ListPointsRequest, error) {
	var req ListPointsRequest
	if len(data) == 0 {
		return req, nil
	}
	err := jsoncodec.DecodeObject(data, func(key, value []byte, dt jsonparser.ValueType) error {
		switch string(key) {
		case "limit":
			if dt == jsonparser.Null {
				return nil
			}
			n, err := jsoncodec.Int(value, dt)
			if err != nil {
				return err
			}
			req.Limit = n
		case "filters":
			if dt == jsonparser.Null {
				return nil
			}
			m, err := jsoncodec.DecodeMapValue(value, dt)
			if err != nil {
				return err
			}
			req.Filters = m
		}
		return nil
	})
	return req, err
}

func decodePointDocument(data []byte, decodeEmbedding bool) (PointDocument, error) {
	var doc PointDocument
	var scratch []byte
	err := jsoncodec.DecodeObject(data, func(key, value []byte, dt jsonparser.ValueType) error {
		switch string(key) {
		case "id":
			s, err := jsoncodec.String(value, dt, &scratch)
			if err != nil {
				return err
			}
			doc.ID = s
		case "scope_key":
			s, err := jsoncodec.String(value, dt, &scratch)
			if err != nil {
				return err
			}
			doc.ScopeKey = s
		case "user_id":
			s, err := jsoncodec.String(value, dt, &scratch)
			if err != nil {
				return err
			}
			doc.UserID = s
		case "agent_id":
			s, err := jsoncodec.String(value, dt, &scratch)
			if err != nil {
				return err
			}
			doc.AgentID = s
		case "run_id":
			s, err := jsoncodec.String(value, dt, &scratch)
			if err != nil {
				return err
			}
			doc.RunID = s
		case "actor_id":
			s, err := jsoncodec.String(value, dt, &scratch)
			if err != nil {
				return err
			}
			doc.ActorID = s
		case "payload":
			if dt == jsonparser.Null {
				return nil
			}
			m, err := jsoncodec.DecodeMapValue(value, dt)
			if err != nil {
				return err
			}
			doc.Payload = m
		case "embedding":
			if !decodeEmbedding || dt == jsonparser.Null {
				return nil
			}
			vec, err := jsoncodec.Float32Slice(value, dt)
			if err != nil {
				return err
			}
			doc.Embedding = vec
		case "updated_at":
			n, err := jsoncodec.Int64(value, dt)
			if err != nil {
				return err
			}
			doc.UpdatedAt = n
		}
		return nil
	})
	return doc, err
}

func decodeGraphRelation(data []byte) (GraphRelation, error) {
	var rel GraphRelation
	var scratch []byte
	err := jsoncodec.DecodeObject(data, func(key, value []byte, dt jsonparser.ValueType) error {
		if dt == jsonparser.Null {
			return nil
		}
		switch string(key) {
		case "source":
			s, err := jsoncodec.String(value, dt, &scratch)
			if err != nil {
				return err
			}
			rel.Source = s
		case "relationship":
			s, err := jsoncodec.String(value, dt, &scratch)
			if err != nil {
				return err
			}
			rel.Relationship = s
		case "destination":
			s, err := jsoncodec.String(value, dt, &scratch)
			if err != nil {
				return err
			}
			rel.Destination = s
		case "source_type":
			s, err := jsoncodec.String(value, dt, &scratch)
			if err != nil {
				return err
			}
			rel.SourceType = s
		case "destination_type":
			s, err := jsoncodec.String(value, dt, &scratch)
			if err != nil {
				return err
			}
			rel.DestinationType = s
		}
		return nil
	})
	return rel, err
}

func decodeGraphAddRequest(data []byte) (GraphAddRequest, error) {
	var req GraphAddRequest
	err := jsoncodec.DecodeObject(data, func(key, value []byte, dt jsonparser.ValueType) error {
		switch string(key) {
		case "filters":
			if dt == jsonparser.Null {
				return nil
			}
			m, err := jsoncodec.DecodeMapValue(value, dt)
			if err != nil {
				return err
			}
			req.Filters = m
		case "relations":
			if dt == jsonparser.Null {
				return nil
			}
			if dt != jsonparser.Array {
				return fmt.Errorf("relations must be an array")
			}
			return jsoncodec.DecodeArray(value, func(item []byte, itemType jsonparser.ValueType) error {
				if itemType != jsonparser.Object {
					return fmt.Errorf("relation entry must be an object")
				}
				rel, err := decodeGraphRelation(item)
				if err != nil {
					return err
				}
				req.Relations = append(req.Relations, rel)
				return nil
			})
		}
		return nil
	})
	return req, err
}

func decodeGraphSearchRequest(data []byte) (GraphSearchRequest, error) {
	var req GraphSearchRequest
	var scratch []byte
	err := jsoncodec.DecodeObject(data, func(key, value []byte, dt jsonparser.ValueType) error {
		switch string(key) {
		case "filters":
			if dt == jsonparser.Null {
				return nil
			}
			m, err := jsoncodec.DecodeMapValue(value, dt)
			if err != nil {
				return err
			}
			req.Filters = m
		case "query":
			if dt == jsonparser.Null {
				return nil
			}
			s, err := jsoncodec.String(value, dt, &scratch)
			if err != nil {
				return err
			}
			req.Query = s
		case "entities":
			if dt == jsonparser.Null {
				return nil
			}
			list, err := jsoncodec.StringSlice(value, dt, &scratch)
			if err != nil {
				return err
			}
			req.Entities = list
		case "limit":
			if dt == jsonparser.Null {
				return nil
			}
			n, err := jsoncodec.Int(value, dt)
			if err != nil {
				return err
			}
			req.Limit = n
		}
		return nil
	})
	return req, err
}

func decodeGraphGetAllRequest(data []byte) (GraphGetAllRequest, error) {
	var req GraphGetAllRequest
	if len(data) == 0 {
		return req, nil
	}
	err := jsoncodec.DecodeObject(data, func(key, value []byte, dt jsonparser.ValueType) error {
		switch string(key) {
		case "filters":
			if dt == jsonparser.Null {
				return nil
			}
			m, err := jsoncodec.DecodeMapValue(value, dt)
			if err != nil {
				return err
			}
			req.Filters = m
		case "limit":
			if dt == jsonparser.Null {
				return nil
			}
			n, err := jsoncodec.Int(value, dt)
			if err != nil {
				return err
			}
			req.Limit = n
		}
		return nil
	})
	return req, err
}

func decodeGraphDeleteAllRequest(data []byte) (GraphDeleteAllRequest, error) {
	var req GraphDeleteAllRequest
	if len(data) == 0 {
		return req, nil
	}
	err := jsoncodec.DecodeObject(data, func(key, value []byte, dt jsonparser.ValueType) error {
		if string(key) == "filters" && dt != jsonparser.Null {
			m, err := jsoncodec.DecodeMapValue(value, dt)
			if err != nil {
				return err
			}
			req.Filters = m
		}
		return nil
	})
	return req, err
}

func decodeGraphEdgeDocument(data []byte) (GraphEdgeDocument, error) {
	var doc GraphEdgeDocument
	var scratch []byte
	err := jsoncodec.DecodeObject(data, func(key, value []byte, dt jsonparser.ValueType) error {
		if dt == jsonparser.Null {
			return nil
		}
		switch string(key) {
		case "id":
			s, err := jsoncodec.String(value, dt, &scratch)
			if err != nil {
				return err
			}
			doc.ID = s
		case "scope":
			s, err := jsoncodec.String(value, dt, &scratch)
			if err != nil {
				return err
			}
			doc.Scope = s
		case "user_id":
			s, err := jsoncodec.String(value, dt, &scratch)
			if err != nil {
				return err
			}
			doc.UserID = s
		case "agent_id":
			s, err := jsoncodec.String(value, dt, &scratch)
			if err != nil {
				return err
			}
			doc.AgentID = s
		case "run_id":
			s, err := jsoncodec.String(value, dt, &scratch)
			if err != nil {
				return err
			}
			doc.RunID = s
		case "filters":
			m, err := jsoncodec.StringMap(value, dt)
			if err != nil {
				return err
			}
			doc.Filters = m
		case "source":
			s, err := jsoncodec.String(value, dt, &scratch)
			if err != nil {
				return err
			}
			doc.Source = s
		case "source_lower":
			s, err := jsoncodec.String(value, dt, &scratch)
			if err != nil {
				return err
			}
			doc.SourceLower = s
		case "source_type":
			s, err := jsoncodec.String(value, dt, &scratch)
			if err != nil {
				return err
			}
			doc.SourceType = s
		case "relationship":
			s, err := jsoncodec.String(value, dt, &scratch)
			if err != nil {
				return err
			}
			doc.Relationship = s
		case "destination":
			s, err := jsoncodec.String(value, dt, &scratch)
			if err != nil {
				return err
			}
			doc.Destination = s
		case "destination_lower":
			s, err := jsoncodec.String(value, dt, &scratch)
			if err != nil {
				return err
			}
			doc.DestinationLower = s
		case "destination_type":
			s, err := jsoncodec.String(value, dt, &scratch)
			if err != nil {
				return err
			}
			doc.DestinationType = s
		case "scope_source":
			s, err := jsoncodec.String(value, dt, &scratch)
			if err != nil {
				return err
			}
			doc.ScopeSource = s
		case "scope_destination":
			s, err := jsoncodec.String(value, dt, &scratch)
			if err != nil {
				return err
			}
			doc.ScopeDestination = s
		case "created_at":
			n, err := jsoncodec.Int64(value, dt)
			if err != nil {
				return err
			}
			doc.CreatedAt = n
		case "updated_at":
			n, err := jsoncodec.Int64(value, dt)
			if err != nil {
				return err
			}
			doc.UpdatedAt = n
		}
		return nil
	})
	return doc, err
}

func stringFromAny(v any) (string, bool) {
	switch val := v.(type) {
	case string:
		return strings.TrimSpace(val), true
	default:
		return "", false
	}
}
