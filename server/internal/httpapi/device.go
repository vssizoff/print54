package httpapi

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"printsystem/contracts"
	"printsystem/server/internal/apperr"
	"printsystem/server/internal/devices"
	"printsystem/server/internal/jobs"
	"printsystem/server/internal/printers"
)

func (s *Server) handleDeviceEnroll(w http.ResponseWriter, r *http.Request) {
	var req devices.EnrollRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, r, err)
		return
	}
	resp, err := s.devices.Enroll(r.Context(), req, s.jobs.Now())
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleDeviceHeartbeat(w http.ResponseWriter, r *http.Request) {
	var req devices.HeartbeatRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, r, err)
		return
	}
	pcID := pcIDFrom(r)
	resp, err := s.devices.Heartbeat(r.Context(), pcID, req, s.jobs.Now())
	if err != nil {
		writeError(w, r, err)
		return
	}
	if req.ServiceStatus != "" {
		_, _ = s.pool.Exec(r.Context(), `UPDATE print_nodes SET updated_at=updated_at WHERE id=$1`, pcID)
	}
	if s.hub != nil {
		resp.Flags["ws_connected"] = s.hub.OnlineCount(pcID) > 0
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleDevicePrintersSync(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Printers []printers.PrinterUpdate `json:"printers"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeError(w, r, err)
		return
	}
	if body.Printers == nil {
		body.Printers = []printers.PrinterUpdate{}
	}
	pcID := pcIDFrom(r)
	res, err := s.printers.Sync(r.Context(), pcID, body.Printers, s.jobs.Now())
	if err != nil {
		writeError(w, r, err)
		return
	}
	if res == nil {
		res = []printers.PrinterSyncResult{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"printers": res})
}

func (s *Server) handleDeviceSync(w http.ResponseWriter, r *http.Request) {
	cursor, _ := strconv.ParseInt(r.URL.Query().Get("cursor"), 10, 64)
	resp, err := s.jobs.Sync(r.Context(), pcIDFrom(r), cursor)
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleDeviceGetJob(w http.ResponseWriter, r *http.Request) {
	j, err := s.jobs.GetDeviceJob(r.Context(), pcIDFrom(r), r.PathValue("job_id"))
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, j)
}

func (s *Server) handleDeviceContent(w http.ResponseWriter, r *http.Request) {
	data, j, err := s.jobs.GetContent(r.Context(), pcIDFrom(r), r.PathValue("job_id"))
	if err != nil {
		writeError(w, r, err)
		return
	}
	w.Header().Set("Content-Type", "application/pdf")
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.Header().Set("X-PDF-SHA256", j.PDFSHA256)
	w.Header().Set("X-Job-Revision", strconv.FormatInt(j.Revision, 10))
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

func (s *Server) handleDeviceReceived(w http.ResponseWriter, r *http.Request) {
	var in jobs.ReceivedInput
	if err := decodeJSON(r, &in); err != nil {
		writeError(w, r, err)
		return
	}
	in.IdempotencyKey = idempotencyKey(r, in.IdempotencyKey)
	j, err := s.jobs.MarkReceived(r.Context(), pcIDFrom(r), r.PathValue("job_id"), in)
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, j)
}

func (s *Server) handleDeviceClaim(w http.ResponseWriter, r *http.Request) {
	var in jobs.ClaimInput
	if r.ContentLength != 0 {
		if err := decodeJSON(r, &in); err != nil {
			writeError(w, r, err)
			return
		}
	}
	in.IdempotencyKey = idempotencyKey(r, in.IdempotencyKey)
	j, err := s.jobs.Claim(r.Context(), pcIDFrom(r), r.PathValue("job_id"), in)
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, j)
}

func decodeSettingsInput(r *http.Request) (jobs.SettingsInput, error) {
	var body struct {
		ExpectedRevision int64                   `json:"expected_revision"`
		PrinterID        string                  `json:"printer_id"`
		CapabilitiesHash string                  `json:"capabilities_hash"`
		Settings         contracts.PrintSettings `json:"settings"`
	}
	if err := decodeJSON(r, &body); err != nil {
		return jobs.SettingsInput{}, err
	}
	if strings.TrimSpace(body.PrinterID) == "" {
		return jobs.SettingsInput{}, apperr.New(apperr.CodeValidation, "printer_id обязателен", nil)
	}
	return jobs.SettingsInput{
		ExpectedRevision: body.ExpectedRevision, PrinterID: body.PrinterID,
		CapabilitiesHash: body.CapabilitiesHash, Settings: body.Settings,
	}, nil
}

func (s *Server) handleDeviceUpdateSettings(w http.ResponseWriter, r *http.Request) {
	in, err := decodeSettingsInput(r)
	if err != nil {
		writeError(w, r, err)
		return
	}
	j, err := s.jobs.UpdateSettingsForDevice(r.Context(), pcIDFrom(r), r.PathValue("job_id"), in)
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, j)
}

func (s *Server) handleDeviceCreateAttempt(w http.ResponseWriter, r *http.Request) {
	var body struct {
		IdempotencyKey string `json:"idempotency_key"`
		PrinterID      string `json:"printer_id"`
	}
	if r.ContentLength != 0 {
		if err := decodeJSON(r, &body); err != nil {
			writeError(w, r, err)
			return
		}
	}
	key := idempotencyKey(r, body.IdempotencyKey)
	if key == "" {
		writeError(w, r, apperr.New(apperr.CodeValidation, "idempotency_key обязателен", nil))
		return
	}
	attempt, j, err := s.jobs.CreateAttempt(r.Context(), pcIDFrom(r), r.PathValue("job_id"), key)
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"attempt": attempt, "job": j})
}

func (s *Server) handleDevicePatchAttempt(w http.ResponseWriter, r *http.Request) {
	var patch jobs.AttemptPatch
	if err := decodeJSON(r, &patch); err != nil {
		writeError(w, r, err)
		return
	}
	attempt, j, err := s.jobs.PatchAttempt(r.Context(), pcIDFrom(r), r.PathValue("job_id"), r.PathValue("attempt_id"), patch)
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"attempt": attempt, "job": j})
}

func (s *Server) handleDeviceDelete(w http.ResponseWriter, r *http.Request) {
	j, err := s.jobs.DeleteForDevice(r.Context(), pcIDFrom(r), r.PathValue("job_id"))
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, j)
}

func (s *Server) handleDeviceEventsBatch(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Events []contracts.LocalOutboxEvent `json:"events"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeError(w, r, err)
		return
	}
	if body.Events == nil {
		body.Events = []contracts.LocalOutboxEvent{}
	}
	if len(body.Events) > 500 {
		writeError(w, r, apperr.New(apperr.CodeValidation, "слишком много событий за один запрос (максимум 500)", nil))
		return
	}
	results, err := s.jobs.ProcessEventBatch(r.Context(), pcIDFrom(r), body.Events)
	if err != nil {
		writeError(w, r, err)
		return
	}
	if results == nil {
		results = []jobs.BatchEventResult{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"results": results})
}

var _ = errors.Is
var _ = io.EOF
var _ = json.Marshal
var _ = time.Now
