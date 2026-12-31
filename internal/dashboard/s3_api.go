package dashboard

import (
	"bytes"
	"errors"
	"io"
	"mime"
	"net/http"
	"strings"

	"github.com/buger/jsonparser"
	"treedb.dev/objstore/backup"
	"treedb.dev/objstore/meter"

	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
)

const maxS3BackupBodyBytes = 16 * 1024

type s3StatusResponse struct {
	Configured bool            `json:"configured"`
	Provider   string          `json:"provider,omitempty"`
	Bucket     string          `json:"bucket,omitempty"`
	Region     string          `json:"region,omitempty"`
	Prefix     string          `json:"prefix,omitempty"`
	CanTrigger bool            `json:"can_trigger"`
	S3         *meter.Snapshot `json:"s3,omitempty"`
	backup.Status
}

func (h *Handler) handleS3Status(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if h == nil || h.md == nil {
		writeJSON(w, http.StatusOK, s3StatusResponse{
			Status: backup.Status{
				Enabled: false,
				Targets: []backup.TargetStatus{},
			},
		})
		return
	}

	reg := h.md.RegistryConfigSnapshot()
	cfgSum := h.md.S3ConfigSummary()
	st := h.md.S3Status()
	if st.Targets == nil {
		st.Targets = []backup.TargetStatus{}
	}
	writeJSON(w, http.StatusOK, s3StatusResponse{
		Configured: cfgSum.Configured,
		Provider:   cfgSum.Provider,
		Bucket:     cfgSum.Bucket,
		Region:     cfgSum.Region,
		Prefix:     cfgSum.Prefix,
		CanTrigger: reg.AllowRepoAdmin,
		S3:         st.Meter,
		Status:     st,
	})
}

func (h *Handler) handleS3Backup(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if h == nil || h.md == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "objstore backup is unavailable"})
		return
	}
	if !h.md.RegistryConfigSnapshot().AllowRepoAdmin {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "manual S3 backup requires allow_repo_admin = true in repos.toml"})
		return
	}
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		writeJSON(w, http.StatusUnsupportedMediaType, map[string]string{"error": "Content-Type must be application/json"})
		return
	}

	body, err := io.ReadAll(io.LimitReader(r.Body, maxS3BackupBodyBytes+1))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "read request body: " + err.Error()})
		return
	}
	if len(body) > maxS3BackupBodyBytes {
		writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "request body too large"})
		return
	}

	var (
		target  string
		scratch []byte
	)
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "request body must be a JSON object"})
		return
	}
	if err := jsoncodec.DecodeObjectStrict(trimmed, func(key, val []byte, dt jsonparser.ValueType) error {
		var dErr error
		switch string(key) {
		case "target":
			target, dErr = jsoncodec.String(val, dt, &scratch)
		default:
			return errors.New("unknown field " + string(key))
		}
		return dErr
	}); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON payload: " + err.Error()})
		return
	}

	summary, status, err := h.md.TriggerS3Backup(r.Context(), strings.TrimSpace(target))
	if err != nil {
		if status <= 0 {
			status = http.StatusInternalServerError
		}
		writeJSON(w, status, map[string]string{"error": err.Error()})
		return
	}
	if status <= 0 {
		status = http.StatusOK
	}
	writeJSON(w, status, summary)
}
