package dashboard

import (
	"net/http"
	"strings"

	"github.com/buger/jsonparser"

	"github.com/tree-db/treedb-repo-mcp/internal/coord"
	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
)

func (h *Handler) handleGetCompute(w http.ResponseWriter, r *http.Request) {
	coordSvc := h.coordService()
	if coordSvc == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "coordination service unavailable"})
		return
	}
	snap, err := coordSvc.ComputePoolSnapshot(r.Context())
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, snap)
}

func (h *Handler) handleRegisterComputeHost(w http.ResponseWriter, r *http.Request) {
	coordSvc := h.coordService()
	if coordSvc == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "coordination service unavailable"})
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	body, err := jsoncodec.ReadAllAndTrim(r.Body, 0)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json: " + err.Error()})
		return
	}
	var req coord.RegisterComputeHostInput
	var scratch []byte
	if err := jsoncodec.DecodeObjectStrict(body, func(key, val []byte, dt jsonparser.ValueType) error {
		var dErr error
		switch string(key) {
		case "host_id":
			req.HostID, dErr = jsoncodec.String(val, dt, &scratch)
		case "os":
			req.OS, dErr = jsoncodec.String(val, dt, &scratch)
		case "arch":
			req.Arch, dErr = jsoncodec.String(val, dt, &scratch)
		case "ssh_target":
			req.SSHTarget, dErr = jsoncodec.String(val, dt, &scratch)
		case "kind":
			req.Kind, dErr = jsoncodec.String(val, dt, &scratch)
		case "tags":
			req.Tags, dErr = jsoncodec.StringSlice(val, dt, &scratch)
		case "provider":
			req.Provider, dErr = jsoncodec.String(val, dt, &scratch)
		case "instance_type":
			req.InstanceType, dErr = jsoncodec.String(val, dt, &scratch)
		case "instance_id":
			req.InstanceID, dErr = jsoncodec.String(val, dt, &scratch)
		case "region":
			req.Region, dErr = jsoncodec.String(val, dt, &scratch)
		case "hourly_cost_usd":
			req.HourlyCostUSD, dErr = jsoncodec.Float64(val, dt)
		case "ephemeral":
			req.Ephemeral, dErr = jsoncodec.BoolPtr(val, dt)
		case "ttl_sec":
			req.TTLSec, dErr = jsoncodec.Int64(val, dt)
		case "cores":
			var v int64
			v, dErr = jsoncodec.Int64(val, dt)
			req.Cores = int(v)
		case "mem_total_gb":
			req.MemTotalGB, dErr = jsoncodec.Float64(val, dt)
		case "max_slots":
			var v int64
			v, dErr = jsoncodec.Int64(val, dt)
			req.MaxSlots = int(v)
		case "mem_reserve_gb":
			req.MemReserveGB, dErr = jsoncodec.Float64Ptr(val, dt)
		case "interactive_bias":
			req.InteractiveBias, dErr = jsoncodec.Float64Ptr(val, dt)
		case "allow_exclusive":
			req.AllowExclusive, dErr = jsoncodec.BoolPtr(val, dt)
		case "exclusive_only":
			req.ExclusiveOnly, dErr = jsoncodec.BoolPtr(val, dt)
		case "status":
			req.Status, dErr = jsoncodec.String(val, dt, &scratch)
		case "notes":
			req.Notes, dErr = jsoncodec.String(val, dt, &scratch)
		}
		return dErr
	}); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json: " + err.Error()})
		return
	}
	rec, err := coordSvc.RegisterComputeHost(r.Context(), req)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, rec)
}

func (h *Handler) handleSetComputeHostStatus(w http.ResponseWriter, r *http.Request) {
	coordSvc := h.coordService()
	if coordSvc == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "coordination service unavailable"})
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	body, err := jsoncodec.ReadAllAndTrim(r.Body, 0)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json: " + err.Error()})
		return
	}
	var hostID, status string
	var scratch []byte
	if err := jsoncodec.DecodeObjectStrict(body, func(key, val []byte, dt jsonparser.ValueType) error {
		var dErr error
		switch string(key) {
		case "host_id":
			hostID, dErr = jsoncodec.String(val, dt, &scratch)
		case "status":
			status, dErr = jsoncodec.String(val, dt, &scratch)
		}
		return dErr
	}); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json: " + err.Error()})
		return
	}
	rec, err := coordSvc.SetComputeHostStatus(r.Context(), hostID, status)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, rec)
}

func (h *Handler) handleRemoveComputeHost(w http.ResponseWriter, r *http.Request) {
	coordSvc := h.coordService()
	if coordSvc == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "coordination service unavailable"})
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	body, err := jsoncodec.ReadAllAndTrim(r.Body, 0)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json: " + err.Error()})
		return
	}
	var hostID string
	var scratch []byte
	if err := jsoncodec.DecodeObjectStrict(body, func(key, val []byte, dt jsonparser.ValueType) error {
		if string(key) == "host_id" {
			var dErr error
			hostID, dErr = jsoncodec.String(val, dt, &scratch)
			return dErr
		}
		return nil
	}); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json: " + err.Error()})
		return
	}
	if err := coordSvc.RemoveComputeHost(r.Context(), hostID); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"removed": true, "host_id": hostID})
}

func (h *Handler) handleReportComputePressure(w http.ResponseWriter, r *http.Request) {
	coordSvc := h.coordService()
	if coordSvc == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "coordination service unavailable"})
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	body, err := jsoncodec.ReadAllAndTrim(r.Body, 0)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json: " + err.Error()})
		return
	}
	var req coord.ComputePressureInput
	var scratch []byte
	if err := jsoncodec.DecodeObjectStrict(body, func(key, val []byte, dt jsonparser.ValueType) error {
		var dErr error
		switch string(key) {
		case "host_id":
			req.HostID, dErr = jsoncodec.String(val, dt, &scratch)
		case "mem_avail_gb":
			req.MemAvailGB, dErr = jsoncodec.Float64Ptr(val, dt)
		case "swap_pressure":
			req.SwapPressure, dErr = jsoncodec.String(val, dt, &scratch)
		case "load1":
			req.Load1, dErr = jsoncodec.Float64(val, dt)
		case "reported_by":
			req.ReportedBy, dErr = jsoncodec.String(val, dt, &scratch)
		case "ttl_sec":
			req.TTLSec, dErr = jsoncodec.Int64(val, dt)
		}
		return dErr
	}); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json: " + err.Error()})
		return
	}
	snap, err := coordSvc.ReportComputePressure(r.Context(), req)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, snap)
}

func (h *Handler) handleReleaseComputeLease(w http.ResponseWriter, r *http.Request) {
	coordSvc := h.coordService()
	if coordSvc == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "coordination service unavailable"})
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	body, err := jsoncodec.ReadAllAndTrim(r.Body, 0)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json: " + err.Error()})
		return
	}
	var req coord.ComputeReleaseInput
	var scratch []byte
	if err := jsoncodec.DecodeObjectStrict(body, func(key, val []byte, dt jsonparser.ValueType) error {
		var dErr error
		switch string(key) {
		case "lease_id":
			req.LeaseID, dErr = jsoncodec.String(val, dt, &scratch)
		case "agent_id":
			req.AgentID, dErr = jsoncodec.String(val, dt, &scratch)
		case "force":
			req.Force, dErr = jsoncodec.Bool(val, dt)
		}
		return dErr
	}); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json: " + err.Error()})
		return
	}
	if strings.TrimSpace(req.AgentID) == "" {
		req.Force = true
	}
	res, err := coordSvc.ReleaseComputeLease(r.Context(), req)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (h *Handler) handleCancelComputeWaiter(w http.ResponseWriter, r *http.Request) {
	coordSvc := h.coordService()
	if coordSvc == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "coordination service unavailable"})
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	body, err := jsoncodec.ReadAllAndTrim(r.Body, 0)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json: " + err.Error()})
		return
	}
	var req coord.ComputeCancelWaitInput
	var scratch []byte
	if err := jsoncodec.DecodeObjectStrict(body, func(key, val []byte, dt jsonparser.ValueType) error {
		var dErr error
		switch string(key) {
		case "waiter_id":
			req.WaiterID, dErr = jsoncodec.String(val, dt, &scratch)
		case "agent_id":
			req.AgentID, dErr = jsoncodec.String(val, dt, &scratch)
		case "session_id":
			req.SessionID, dErr = jsoncodec.String(val, dt, &scratch)
		}
		return dErr
	}); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json: " + err.Error()})
		return
	}
	if strings.TrimSpace(req.WaiterID) == "" && strings.TrimSpace(req.AgentID) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "waiter_id or agent_id is required"})
		return
	}
	res, err := coordSvc.CancelComputeWait(r.Context(), req)
	if err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "not found") {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, res)
}
