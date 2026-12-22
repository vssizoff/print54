package queue

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"printsystem/contracts"
	"printsystem/desktop/service/internal/adapter"
	"printsystem/desktop/service/internal/apperr"
	"printsystem/desktop/service/internal/config"
	"printsystem/desktop/service/internal/store"
)

type fakeAdapter struct {
	mu           sync.Mutex
	printers     []adapter.PrinterInfo
	caps         contracts.PrinterCapabilities
	submitCount  int
	submissions  []adapter.Submission
	jobStates    []adapter.JobState
	printerState contracts.PrinterState
	failSubmit   error
	failCaps     error
}

func newFakeAdapter() *fakeAdapter {
	caps := contracts.PrinterCapabilities{
		SchemaVersion: 1,
		Adapter:       "fake-cups",
		Defaults: contracts.CapabilityDefaults{
			Copies: 1, Orientation: "auto", Duplex: "one-sided", ColorMode: "monochrome",
			MediaSizeID: "iso_a4_210x297mm", Scaling: "actual", NUp: 1, Collate: boolPtr(true),
		},
		Standard: contracts.StandardCapabilities{
			MediaSizes:   []contracts.MediaSize{{ID: "iso_a4_210x297mm", Label: "A4"}},
			DuplexModes:  []string{"one-sided"},
			ColorModes:   []string{"monochrome", "color"},
			MaxCopies:    99,
			NUpValues:    []int{1},
			Orientations: []string{"auto", "portrait", "landscape"},
			Scalings:     []string{"actual", "fit"},
		},
		VendorOptions: []contracts.VendorOptionSchema{
			{ID: "media-type", Label: "Тип бумаги", Type: "enum", Values: []contracts.OptionValue{{ID: "plain", Label: "Обычная"}}, Default: "plain", Available: true, Editable: true},
		},
	}
	caps.Seal()
	return &fakeAdapter{
		printers: []adapter.PrinterInfo{{
			OSPrinterKey: "cups:DCP-T510W", SystemName: "DCP-T510W", Description: "Brother DCP-T510W", State: contracts.PrinterReady,
		}},
		caps: caps, printerState: contracts.PrinterReady, jobStates: []adapter.JobState{},
	}
}

func (f *fakeAdapter) Name() string { return "fake-cups" }

func (f *fakeAdapter) ListPrinters(ctx context.Context) ([]adapter.PrinterInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]adapter.PrinterInfo{}, f.printers...), nil
}

func (f *fakeAdapter) GetCapabilities(ctx context.Context, systemName string) (contracts.PrinterCapabilities, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failCaps != nil {
		return contracts.PrinterCapabilities{}, f.failCaps
	}
	return f.caps, nil
}

func (f *fakeAdapter) GetPrinterStatus(ctx context.Context, systemName string) (contracts.PrinterState, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.printerState, nil
}

func (f *fakeAdapter) Submit(ctx context.Context, sub adapter.Submission) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failSubmit != nil {
		return "", f.failSubmit
	}
	if _, err := os.Stat(sub.PDFPath); err != nil {
		return "", fmt.Errorf("pdf missing: %w", err)
	}
	f.submitCount++
	f.submissions = append(f.submissions, sub)
	return fmt.Sprintf("os-%d", f.submitCount), nil
}

func (f *fakeAdapter) GetJobStatus(ctx context.Context, systemName, osJobID string) (adapter.JobStatus, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.jobStates) == 0 {
		return adapter.JobStatus{State: adapter.JobQueued}, nil
	}
	st := f.jobStates[0]
	if len(f.jobStates) > 1 {
		f.jobStates = f.jobStates[1:]
	}
	return adapter.JobStatus{State: st, Raw: map[string]any{"state": string(st)}}, nil
}

func (f *fakeAdapter) Cancel(ctx context.Context, systemName, osJobID string) error { return nil }

func (f *fakeAdapter) setJobStates(states ...adapter.JobState) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.jobStates = states
}

type fakeServer struct {
	t   *testing.T
	srv *httptest.Server

	mu              sync.Mutex
	jobs            map[string]contracts.Job
	pdfs            map[string][]byte
	printers        map[string]string // os key -> printer id
	attempts        map[string]contracts.PrintAttempt
	printerPub      map[string]bool
	printerCaps     map[string]contracts.PrinterCapabilities
	requests        []string
	batchCalls      int
	conflictOnClaim bool
	conflictOnBatch bool
	events          []contracts.DeviceEvent
	cursor          int64
}

func newFakeServer(t *testing.T) *fakeServer {
	fs := &fakeServer{
		t: t, jobs: map[string]contracts.Job{}, pdfs: map[string][]byte{}, printers: map[string]string{},
		attempts: map[string]contracts.PrintAttempt{}, printerPub: map[string]bool{},
		printerCaps: map[string]contracts.PrinterCapabilities{}, cursor: 1,
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/v1/device/enroll", fs.handleEnroll)
	mux.HandleFunc("POST /api/v1/device/heartbeat", fs.handleHeartbeat)
	mux.HandleFunc("POST /api/v1/device/printers/sync", fs.handlePrinterSync)
	mux.HandleFunc("GET /api/v1/device/sync", fs.handleSync)
	mux.HandleFunc("GET /api/v1/device/jobs/{job_id}", fs.handleGetJob)
	mux.HandleFunc("GET /api/v1/device/jobs/{job_id}/content", fs.handleContent)
	mux.HandleFunc("POST /api/v1/device/jobs/{job_id}/received", fs.handleReceived)
	mux.HandleFunc("POST /api/v1/device/jobs/{job_id}/claim", fs.handleClaim)
	mux.HandleFunc("PUT /api/v1/device/jobs/{job_id}/settings", fs.handleSettings)
	mux.HandleFunc("POST /api/v1/device/jobs/{job_id}/attempts", fs.handleCreateAttempt)
	mux.HandleFunc("PATCH /api/v1/device/jobs/{job_id}/attempts/{attempt_id}", fs.handlePatchAttempt)
	mux.HandleFunc("DELETE /api/v1/device/jobs/{job_id}", fs.handleDelete)
	mux.HandleFunc("POST /api/v1/device/events/batch", fs.handleBatch)
	fs.srv = httptest.NewServer(mux)
	t.Cleanup(fs.srv.Close)
	return fs
}

func (fs *fakeServer) writeError(w http.ResponseWriter, status int, code, msg string, details map[string]any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": code, "message": msg, "details": details}})
}

func (fs *fakeServer) addQueuedJob(id string, pdf []byte) contracts.Job {
	sum := sha256.Sum256(pdf)
	pid := "printer-1"
	pc := "pc-1"
	now := time.Now().UTC()
	caps := newFakeAdapter().caps
	j := contracts.Job{
		ID: id, UserTelegramID: 1, PCID: &pc, PrinterID: &pid,
		SourceFilename: id + ".pdf", SourceMIME: "application/pdf", SourceSize: int64(len(pdf)),
		SourceSHA256: sum2hex(pdf), PDFSHA256: hex.EncodeToString(sum[:]), PageCount: 3,
		Settings: contracts.DefaultSettingsForCapabilities(caps), SettingsSchemaVersion: 1,
		CapabilitiesHash: caps.CapabilityHash, Revision: 1, Status: contracts.JobQueued,
		SettingsOwner: contracts.OwnerTelegram, CreatedAt: now, UpdatedAt: now, ExpiresAt: now.Add(24 * time.Hour),
	}
	fs.mu.Lock()
	fs.jobs[id] = j
	fs.pdfs[id] = pdf
	fs.mu.Unlock()
	return j
}

func sum2hex(b []byte) string { s := sha256.Sum256(b); return hex.EncodeToString(s[:]) }

func boolPtr(b bool) *bool { return &b }

func (fs *fakeServer) handleEnroll(w http.ResponseWriter, r *http.Request) {
	now := time.Now().UTC()
	_ = json.NewEncoder(w).Encode(map[string]any{
		"pc_id": "pc-1", "server_time": now, "heartbeat_interval": "15s", "connection_lease": "45s",
		"lease_until": now.Add(45 * time.Second), "sync_cursor": 1,
	})
}

func (fs *fakeServer) authorized(r *http.Request) bool {
	return r.Header.Get("X-PC-ID") == "pc-1" && r.Header.Get("X-PC-Credential") != ""
}

func (fs *fakeServer) handleHeartbeat(w http.ResponseWriter, r *http.Request) {
	if !fs.authorized(r) {
		fs.writeError(w, 401, "UNAUTHORIZED", "bad credentials", nil)
		return
	}
	now := time.Now().UTC()
	_ = json.NewEncoder(w).Encode(map[string]any{
		"server_time": now, "lease_until": now.Add(45 * time.Second),
		"heartbeat_interval": "15s", "connection_lease": "45s", "flags": map[string]any{"ws_connected": false},
	})
}

func (fs *fakeServer) handlePrinterSync(w http.ResponseWriter, r *http.Request) {
	if !fs.authorized(r) {
		fs.writeError(w, 401, "UNAUTHORIZED", "bad credentials", nil)
		return
	}
	var body struct {
		Printers []struct {
			OSPrinterKey string                        `json:"os_printer_key"`
			Published    bool                          `json:"published"`
			Installed    bool                          `json:"installed"`
			Capabilities contracts.PrinterCapabilities `json:"capabilities"`
		} `json:"printers"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	fs.mu.Lock()
	var out []map[string]any
	for _, p := range body.Printers {
		id := fs.printers[p.OSPrinterKey]
		if id == "" {
			id = "printer-1"
			fs.printers[p.OSPrinterKey] = id
		}
		fs.printerPub[p.OSPrinterKey] = p.Published
		fs.printerCaps[p.OSPrinterKey] = p.Capabilities
		out = append(out, map[string]any{
			"os_printer_key": p.OSPrinterKey, "printer_id": id, "published": p.Published,
			"installed": p.Installed, "capabilities_hash": p.Capabilities.CapabilityHash,
		})
	}
	fs.mu.Unlock()
	_ = json.NewEncoder(w).Encode(map[string]any{"printers": out})
}

func (fs *fakeServer) activeJobs() []contracts.Job {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	out := []contracts.Job{}
	for _, j := range fs.jobs {
		if j.Status != contracts.JobCompleted && j.Status != contracts.JobCancelled && j.Status != contracts.JobDeletedOnPC && j.Status != contracts.JobExpired {
			out = append(out, j)
		}
	}
	return out
}

func (fs *fakeServer) handleSync(w http.ResponseWriter, r *http.Request) {
	if !fs.authorized(r) {
		fs.writeError(w, 401, "UNAUTHORIZED", "bad credentials", nil)
		return
	}
	fs.mu.Lock()
	ev := append([]contracts.DeviceEvent{}, fs.events...)
	cur := fs.cursor
	fs.mu.Unlock()
	now := time.Now().UTC()
	_ = json.NewEncoder(w).Encode(map[string]any{"server_time": now, "cursor": cur, "events": ev, "jobs": fs.activeJobs()})
}

func (fs *fakeServer) handleGetJob(w http.ResponseWriter, r *http.Request) {
	if !fs.authorized(r) {
		fs.writeError(w, 401, "UNAUTHORIZED", "bad credentials", nil)
		return
	}
	fs.mu.Lock()
	j, ok := fs.jobs[r.PathValue("job_id")]
	fs.mu.Unlock()
	if !ok {
		fs.writeError(w, 404, "NOT_FOUND", "not found", nil)
		return
	}
	_ = json.NewEncoder(w).Encode(j)
}

func (fs *fakeServer) handleContent(w http.ResponseWriter, r *http.Request) {
	if !fs.authorized(r) {
		fs.writeError(w, 401, "UNAUTHORIZED", "bad credentials", nil)
		return
	}
	id := r.PathValue("job_id")
	fs.mu.Lock()
	j, ok := fs.jobs[id]
	data := fs.pdfs[id]
	fs.mu.Unlock()
	if !ok || len(data) == 0 {
		fs.writeError(w, 404, "JOB_EXPIRED", "no file", nil)
		return
	}
	w.Header().Set("Content-Type", "application/pdf")
	w.Header().Set("X-PDF-SHA256", j.PDFSHA256)
	_, _ = w.Write(data)
}

func (fs *fakeServer) handleReceived(w http.ResponseWriter, r *http.Request) {
	if !fs.authorized(r) {
		fs.writeError(w, 401, "UNAUTHORIZED", "bad credentials", nil)
		return
	}
	id := r.PathValue("job_id")
	fs.mu.Lock()
	defer fs.mu.Unlock()
	j, ok := fs.jobs[id]
	if !ok {
		fs.writeError(w, 404, "NOT_FOUND", "not found", nil)
		return
	}
	if j.Status == contracts.JobQueued {
		now := time.Now().UTC()
		j.Status = contracts.JobReceived
		j.PCReceivedAt = &now
		j.Revision++
		j.UpdatedAt = now
		fs.jobs[id] = j
	}
	_ = json.NewEncoder(w).Encode(j)
}

func (fs *fakeServer) handleClaim(w http.ResponseWriter, r *http.Request) {
	if !fs.authorized(r) {
		fs.writeError(w, 401, "UNAUTHORIZED", "bad credentials", nil)
		return
	}
	id := r.PathValue("job_id")
	var in map[string]any
	_ = json.NewDecoder(r.Body).Decode(&in)
	fs.mu.Lock()
	defer fs.mu.Unlock()
	j, ok := fs.jobs[id]
	if !ok {
		fs.writeError(w, 404, "NOT_FOUND", "not found", nil)
		return
	}
	if fs.conflictOnClaim && j.SettingsOwner == contracts.OwnerTelegram {
		res := map[string]any{
			"status": "conflict", "code": "OFFLINE_REVISION_CONFLICT", "message": "stale",
			"base_revision": in["base_revision"], "server_revision": j.Revision,
			"server_settings": j.Settings, "server_printer_id": j.PrinterID,
			"local_settings": in["local_settings"], "local_printer_id": in["local_printer_id"],
			"server_owner": j.SettingsOwner,
		}
		fs.writeError(w, 409, "OFFLINE_REVISION_CONFLICT", "stale", res)
		return
	}
	if j.SettingsOwner == contracts.OwnerTelegram {
		now := time.Now().UTC()
		j.SettingsOwner = contracts.OwnerPC
		j.PCClaimedAt = &now
		j.Revision++
		j.SyncConflict = false
		j.UpdatedAt = now
		fs.jobs[id] = j
	}
	_ = json.NewEncoder(w).Encode(j)
}

func (fs *fakeServer) handleSettings(w http.ResponseWriter, r *http.Request) {
	if !fs.authorized(r) {
		fs.writeError(w, 401, "UNAUTHORIZED", "bad credentials", nil)
		return
	}
	id := r.PathValue("job_id")
	var body struct {
		ExpectedRevision int64                   `json:"expected_revision"`
		PrinterID        string                  `json:"printer_id"`
		CapabilitiesHash string                  `json:"capabilities_hash"`
		Settings         contracts.PrintSettings `json:"settings"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	fs.mu.Lock()
	defer fs.mu.Unlock()
	j, ok := fs.jobs[id]
	if !ok {
		fs.writeError(w, 404, "NOT_FOUND", "not found", nil)
		return
	}
	if body.ExpectedRevision != j.Revision {
		fs.writeError(w, 409, "REVISION_CONFLICT", "revision conflict", map[string]any{"current_revision": j.Revision, "job": j})
		return
	}
	j.Settings = body.Settings
	j.PrinterID = &body.PrinterID
	j.CapabilitiesHash = body.CapabilitiesHash
	j.Revision++
	j.SyncConflict = false
	j.UpdatedAt = time.Now().UTC()
	fs.jobs[id] = j
	_ = json.NewEncoder(w).Encode(j)
}

func (fs *fakeServer) handleCreateAttempt(w http.ResponseWriter, r *http.Request) {
	if !fs.authorized(r) {
		fs.writeError(w, 401, "UNAUTHORIZED", "bad credentials", nil)
		return
	}
	id := r.PathValue("job_id")
	var body struct {
		IdempotencyKey string `json:"idempotency_key"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	fs.mu.Lock()
	defer fs.mu.Unlock()
	j, ok := fs.jobs[id]
	if !ok {
		fs.writeError(w, 404, "NOT_FOUND", "not found", nil)
		return
	}
	now := time.Now().UTC()
	att := contracts.PrintAttempt{
		ID: "attempt-1", JobID: id, AttemptNo: 1, PCID: "pc-1", PrinterID: ptr(j.PrinterID),
		SettingsSnapshot: j.Settings, Status: contracts.AttemptStarting, StartedAt: now,
	}
	fs.attempts[att.ID] = att
	j.Status = contracts.JobPrinting
	j.SettingsOwner = contracts.OwnerPC
	j.Revision++
	j.UpdatedAt = now
	fs.jobs[id] = j
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(map[string]any{"attempt": att, "job": j})
}

func ptr(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func (fs *fakeServer) handlePatchAttempt(w http.ResponseWriter, r *http.Request) {
	if !fs.authorized(r) {
		fs.writeError(w, 401, "UNAUTHORIZED", "bad credentials", nil)
		return
	}
	fs.writeError(w, 400, "NOT_IMPLEMENTED", "unused", nil)
}

func (fs *fakeServer) handleDelete(w http.ResponseWriter, r *http.Request) {
	if !fs.authorized(r) {
		fs.writeError(w, 401, "UNAUTHORIZED", "bad credentials", nil)
		return
	}
	id := r.PathValue("job_id")
	fs.mu.Lock()
	defer fs.mu.Unlock()
	j, ok := fs.jobs[id]
	if !ok {
		fs.writeError(w, 404, "NOT_FOUND", "not found", nil)
		return
	}
	j.Status = contracts.JobDeletedOnPC
	j.Revision++
	now := time.Now().UTC()
	j.DeletedAt = &now
	j.UpdatedAt = now
	fs.jobs[id] = j
	_ = json.NewEncoder(w).Encode(j)
}

func (fs *fakeServer) handleBatch(w http.ResponseWriter, r *http.Request) {
	if !fs.authorized(r) {
		fs.writeError(w, 401, "UNAUTHORIZED", "bad credentials", nil)
		return
	}
	var body struct {
		Events []contracts.LocalOutboxEvent `json:"events"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	fs.mu.Lock()
	fs.batchCalls++
	fs.mu.Unlock()
	var results []map[string]any
	for _, ev := range body.Events {
		res := map[string]any{"event_id": ev.EventID, "status": "accepted"}
		fs.mu.Lock()
		j := fs.jobs[ev.JobID]
		switch ev.EventType {
		case contracts.LocalEventAttemptStarted:
			now := time.Now().UTC()
			att := contracts.PrintAttempt{ID: "attempt-1", JobID: ev.JobID, AttemptNo: 1, PCID: "pc-1", PrinterID: ptr(j.PrinterID), SettingsSnapshot: j.Settings, Status: contracts.AttemptStarting, StartedAt: now}
			fs.attempts[att.ID] = att
			j.Status = contracts.JobPrinting
			j.SettingsOwner = contracts.OwnerPC
			j.Revision++
			j.UpdatedAt = now
			fs.jobs[ev.JobID] = j
			res["attempt_id"] = att.ID
			res["job"] = j
		case contracts.LocalEventAttemptStatus:
			status, _ := ev.Payload["status"].(string)
			attID, _ := ev.Payload["attempt_id"].(string)
			att, ok := fs.attempts[attID]
			if !ok {
				res["status"] = "error"
				res["code"] = "NOT_FOUND"
				res["message"] = "attempt not found"
				break
			}
			now := time.Now().UTC()
			switch status {
			case "submitted":
				att.Status = contracts.AttemptSubmitted
				att.SubmittedAt = &now
			case "processing":
				att.Status = contracts.AttemptProcessing
			case "completed":
				att.Status = contracts.AttemptCompleted
				att.FinishedAt = &now
				if j.Status == contracts.JobPrinting {
					j.Status = contracts.JobCompleted
					j.CompletedAt = &now
					j.Revision++
					j.UpdatedAt = now
				}
			case "failed":
				att.Status = contracts.AttemptFailed
				att.FinishedAt = &now
				if j.Status == contracts.JobPrinting {
					j.Status = contracts.JobFailed
					j.Revision++
					j.UpdatedAt = now
				}
			}
			if osid, ok := ev.Payload["os_job_id"].(string); ok {
				att.OSJobID = &osid
			}
			fs.attempts[attID] = att
			fs.jobs[ev.JobID] = j
			res["job"] = j
		case contracts.LocalEventReceived:
			if j.Status == contracts.JobQueued {
				j.Status = contracts.JobReceived
				j.Revision++
				fs.jobs[ev.JobID] = j
			}
			res["job"] = j
		case contracts.LocalEventClaim:
			if fs.conflictOnBatch {
				res["status"] = "conflict"
				res["code"] = "OFFLINE_REVISION_CONFLICT"
				res["message"] = "stale revision"
				res["conflict"] = map[string]any{
					"code": "OFFLINE_REVISION_CONFLICT", "server_revision": j.Revision, "base_revision": ev.BaseRevision,
					"server_settings": j.Settings, "local_settings": ev.Payload["local_settings"],
					"server_owner": j.SettingsOwner, "server_printer_id": j.PrinterID, "local_printer_id": ev.Payload["local_printer_id"],
				}
				res["job"] = j
				fs.jobs[ev.JobID] = j
			} else {
				now := time.Now().UTC()
				j.SettingsOwner = contracts.OwnerPC
				j.PCClaimedAt = &now
				j.Revision++
				fs.jobs[ev.JobID] = j
				res["job"] = j
			}
		case contracts.LocalEventSettingsChanged:
			if fs.conflictOnBatch {
				res["status"] = "conflict"
				res["code"] = "OFFLINE_REVISION_CONFLICT"
				res["message"] = "stale revision"
				res["conflict"] = map[string]any{
					"code": "OFFLINE_REVISION_CONFLICT", "server_revision": j.Revision, "base_revision": ev.BaseRevision,
					"server_settings": j.Settings, "local_settings": ev.Payload["settings"],
					"server_owner": j.SettingsOwner, "server_printer_id": j.PrinterID, "local_printer_id": ev.Payload["printer_id"],
				}
				res["job"] = j
				fs.jobs[ev.JobID] = j
			} else {
				if raw, err := json.Marshal(ev.Payload["settings"]); err == nil {
					var s contracts.PrintSettings
					if json.Unmarshal(raw, &s) == nil {
						j.Settings = s
					}
				}
				if pid, ok := ev.Payload["printer_id"].(string); ok {
					j.PrinterID = &pid
				}
				j.Revision++
				fs.jobs[ev.JobID] = j
				res["job"] = j
			}
		case contracts.LocalEventDelete:
			j.Status = contracts.JobDeletedOnPC
			j.Revision++
			fs.jobs[ev.JobID] = j
			res["job"] = j
		}
		fs.mu.Unlock()
		results = append(results, res)
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"results": results})
}

func newTestEngine(t *testing.T, ad adapter.PrinterAdapter) (*Engine, config.Paths) {
	t.Helper()
	dir := t.TempDir()
	paths := config.Paths{
		DataDir: dir, ConfigPath: filepath.Join(dir, "agent.json"), FilesDir: filepath.Join(dir, "files"),
		DBPath: filepath.Join(dir, "queue.db"), SocketPath: filepath.Join(dir, "print.sock"),
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	e, err := New(paths, ad, log)
	if err != nil {
		t.Fatalf("new engine: %v", err)
	}
	t.Cleanup(func() { _ = e.Close() })
	return e, paths
}

func (e *Engine) testSetOffline(leaseExpired bool) {
	e.mu.Lock()
	e.online = false
	if leaseExpired {
		e.leaseUntil = time.Now().UTC().Add(-time.Second)
	} else {
		e.leaseUntil = time.Now().UTC().Add(40 * time.Second)
	}
	e.mu.Unlock()
}

func (e *Engine) testSetOnline() {
	e.mu.Lock()
	e.online = true
	e.revoked = false
	e.leaseUntil = time.Now().UTC().Add(45 * time.Second)
	e.mu.Unlock()
}

func setupEnrolled(t *testing.T, fs *fakeServer, ad adapter.PrinterAdapter) *Engine {
	t.Helper()
	e, _ := newTestEngine(t, ad)
	ctx := context.Background()
	if _, err := e.Enroll(ctx, fs.srv.URL, "token-1", "TestPC"); err != nil {
		t.Fatalf("enroll: %v", err)
	}
	if err := e.RefreshPrinters(ctx); err != nil {
		t.Fatalf("refresh printers: %v", err)
	}
	return e
}

func TestEnrollSyncDownloadAtomicAndReceive(t *testing.T) {
	fs := newFakeServer(t)
	pdf := []byte("%PDF-1.4 test normalized content")
	fs.addQueuedJob("job-1", pdf)
	ad := newFakeAdapter()
	e := setupEnrolled(t, fs, ad)

	if err := e.pullSync(context.Background()); err != nil {
		t.Fatalf("pullSync: %v", err)
	}
	lj, ok, err := e.store.GetJob("job-1")
	if err != nil || !ok {
		t.Fatalf("job not stored: %v ok=%v", err, ok)
	}
	if lj.Status != contracts.JobReceived || !lj.Downloaded || !lj.ReceivedAcked {
		t.Fatalf("unexpected local job state: status=%s downloaded=%v acked=%v err=%s", lj.Status, lj.Downloaded, lj.ReceivedAcked, lj.LastError)
	}
	data, err := os.ReadFile(lj.PDFPath)
	if err != nil || string(data) != string(pdf) {
		t.Fatalf("downloaded file mismatch: %v", err)
	}
	if lj.PDFSHA256 != sum2hex(pdf) {
		t.Fatalf("sha mismatch")
	}
	fs.mu.Lock()
	sj := fs.jobs["job-1"]
	fs.mu.Unlock()
	if sj.Status != contracts.JobReceived || sj.Revision != 2 {
		t.Fatalf("server job not ACKed: %+v", sj.Status)
	}

	// Printer defaults are unpublished and get a server mapping.
	pr, err := e.ListPrinters()
	if err != nil || len(pr) != 1 {
		t.Fatalf("printers: %v %v", pr, err)
	}
	if pr[0].Published || pr[0].ServerID != "printer-1" {
		t.Fatalf("unexpected printer: %+v", pr[0])
	}
}

func TestCorruptContentIsRejectedBeforeCommit(t *testing.T) {
	fs := newFakeServer(t)
	pdf := []byte("%PDF-1.4 original")
	fs.addQueuedJob("job-bad", pdf)
	// Corrupt stored bytes but advertise the original hash -> mismatch.
	fs.mu.Lock()
	fs.pdfs["job-bad"] = []byte("%PDF-1.4 tampered")
	fs.mu.Unlock()
	ad := newFakeAdapter()
	e := setupEnrolled(t, fs, ad)
	_ = e.pullSync(context.Background())
	lj, ok, _ := e.store.GetJob("job-bad")
	if !ok {
		t.Fatalf("job missing")
	}
	if lj.Downloaded || lj.ReceivedAcked || lj.PDFPath != "" {
		t.Fatalf("corrupt document was committed: %+v", lj)
	}
	if !strings.Contains(lj.LastError, "SHA-256") {
		t.Fatalf("expected sha error, got %q", lj.LastError)
	}
	fs.mu.Lock()
	st := fs.jobs["job-bad"].Status
	fs.mu.Unlock()
	if st != contracts.JobQueued {
		t.Fatalf("server should not be ACKed, status=%s", st)
	}
}

func TestOfflineClaimSettingsFreezeAndPrint(t *testing.T) {
	fs := newFakeServer(t)
	pdf := []byte("%PDF-1.4 offline print test")
	fs.addQueuedJob("job-2", pdf)
	ad := newFakeAdapter()
	e := setupEnrolled(t, fs, ad)
	ctx := context.Background()
	if err := e.pullSync(ctx); err != nil {
		t.Fatalf("sync: %v", err)
	}
	lj, _, _ := e.store.GetJob("job-2")
	baseRev := lj.Revision

	// Lease active while offline: claim/edit must be frozen.
	e.testSetOffline(false)
	if _, err := e.OpenJob(ctx, "job-2"); err == nil || !strings.Contains(err.Error(), "lease") && appErrCode(err) != apperr.CodeLeaseActive {
		t.Fatalf("expected lease freeze on open, got %v", err)
	}

	// Lease expired: offline claim is allowed and records base_revision.
	e.testSetOffline(true)
	v, err := e.OpenJob(ctx, "job-2")
	if err != nil {
		t.Fatalf("offline open: %v", err)
	}
	if v.Local.SettingsOwner != contracts.OwnerPC || v.Local.Revision != baseRev+1 {
		t.Fatalf("claim not applied optimistically: owner=%s rev=%d", v.Local.SettingsOwner, v.Local.Revision)
	}
	evs, _ := e.store.ListAllEvents(200)
	if len(evs) != 1 || evs[0].EventType != contracts.LocalEventClaim || evs[0].BaseRevision != baseRev {
		t.Fatalf("claim outbox unexpected: %+v", evs)
	}

	// Offline settings save.
	settings := cloneSettings(v.Local.Job.Settings)
	settings.Copies = 3
	v2, err := e.SaveJobSettings(ctx, SaveSettingsInput{
		JobID: "job-2", ExpectedRevision: v.Local.Revision, PrinterKey: "cups:DCP-T510W",
		CapabilitiesHash: ad.caps.CapabilityHash, Settings: settings,
	})
	if err != nil {
		t.Fatalf("offline save settings: %v", err)
	}
	if v2.Local.Revision != baseRev+2 || v2.Local.Job.Settings.Copies != 3 {
		t.Fatalf("settings not applied: rev=%d copies=%d", v2.Local.Revision, v2.Local.Job.Settings.Copies)
	}

	// Offline print: no auto print before explicit call, exactly one submit.
	if ad.submitCount != 0 {
		t.Fatalf("no automatic submit allowed")
	}
	ad.setJobStates(adapter.JobQueued, adapter.JobProcessing, adapter.JobCompleted)
	pv, err := e.StartPrint(ctx, PrintInput{JobID: "job-2"})
	if err != nil {
		t.Fatalf("offline print: %v", err)
	}
	if pv.Local.Status != contracts.JobPrinting || len(pv.Attempts) != 1 {
		t.Fatalf("print not started: %+v", pv.Local.Status)
	}
	if ad.submitCount != 1 || ad.submissions[0].Settings.Copies != 3 {
		t.Fatalf("submission mismatch: count=%d", ad.submitCount)
	}
	// Poll spooler to completion.
	e.pollAttemptsOnce(ctx)
	e.pollAttemptsOnce(ctx)
	e.pollAttemptsOnce(ctx)
	done, _, _ := e.store.GetJob("job-2")
	if done.Status != contracts.JobCompleted || done.Downloaded || done.PDFPath != "" {
		t.Fatalf("expected completed + file deleted: status=%s downloaded=%v path=%s", done.Status, done.Downloaded, done.PDFPath)
	}
	if ad.submitCount != 1 {
		t.Fatalf("no automatic retry allowed")
	}
	// Outbox contains claim, settings_changed, attempt_started, attempt_status events.
	events, _ := e.store.ListAllEvents(200)
	var types []string
	for _, ev := range events {
		types = append(types, ev.EventType)
	}
	joined := strings.Join(types, ",")
	for _, want := range []string{"claim", "settings_changed", "attempt_started", "attempt_status"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("missing outbox event %s in %s", want, joined)
		}
	}

	// Reconnect and flush: server accepts all events, attempt gets server ID.
	e.testSetOnline()
	if err := e.flushOutbox(ctx); err != nil {
		t.Fatalf("flush: %v", err)
	}
	if err := e.flushOutbox(ctx); err != nil {
		t.Fatalf("flush2: %v", err)
	}
	pending, _ := e.store.CountPendingEvents()
	if pending != 0 {
		evs, _ := e.store.ListAllEvents(200)
		for _, ev := range evs {
			t.Logf("EV %s %s status=%s err=%s idem=%s local=%s payload=%v", ev.EventID, ev.EventType, ev.Status, ev.LastError, ev.IdempotencyKey, ev.LocalAttemptID, ev.Payload)
		}
		t.Fatalf("expected all events flushed, pending=%d", pending)
	}
	fs.mu.Lock()
	final := fs.jobs["job-2"]
	fs.mu.Unlock()
	if final.Status != contracts.JobCompleted || final.SettingsOwner != contracts.OwnerPC || final.Settings.Copies != 3 {
		t.Fatalf("server state after sync: status=%s owner=%s copies=%d", final.Status, final.SettingsOwner, final.Settings.Copies)
	}
}

func appErrCode(err error) string {
	var ae *apperr.Error
	if asAppErr(err, &ae) {
		return ae.Code
	}
	return ""
}

func asAppErr(err error, target **apperr.Error) bool {
	for err != nil {
		if ae, ok := err.(*apperr.Error); ok {
			*target = ae
			return true
		}
		type unwrapper interface{ Unwrap() error }
		u, ok := err.(unwrapper)
		if !ok {
			return false
		}
		err = u.Unwrap()
	}
	return false
}

func TestOfflineClaimConflictAndReconciliation(t *testing.T) {
	fs := newFakeServer(t)
	pdf := []byte("%PDF-1.4 conflict test")
	fs.addQueuedJob("job-3", pdf)
	ad := newFakeAdapter()
	e := setupEnrolled(t, fs, ad)
	ctx := context.Background()
	_ = e.pullSync(ctx)

	// Make offline changes while lease is expired.
	e.testSetOffline(true)
	v, err := e.OpenJob(ctx, "job-3")
	if err != nil {
		t.Fatalf("offline open: %v", err)
	}
	settings := cloneSettings(v.Local.Job.Settings)
	settings.Copies = 2
	_, err = e.SaveJobSettings(ctx, SaveSettingsInput{
		JobID: "job-3", ExpectedRevision: v.Local.Revision, PrinterKey: "cups:DCP-T510W",
		CapabilitiesHash: ad.caps.CapabilityHash, Settings: settings,
	})
	if err != nil {
		t.Fatalf("offline save: %v", err)
	}
	// Server changed meanwhile (e.g. Telegram edit): bump revision + settings.
	fs.mu.Lock()
	sj := fs.jobs["job-3"]
	sj.Revision = 7
	sj.Settings.Copies = 5
	fs.jobs["job-3"] = sj
	fs.conflictOnBatch = true
	fs.mu.Unlock()

	e.testSetOnline()
	if err := e.flushOutbox(ctx); err != nil {
		t.Fatalf("flush conflict: %v", err)
	}
	lj, _, _ := e.store.GetJob("job-3")
	if !lj.SyncConflict || lj.Conflict == nil {
		t.Fatalf("expected sync_conflict, got %+v", lj)
	}
	if lj.Conflict.ServerRevision != 7 || lj.Conflict.LocalSettings == nil || lj.Conflict.LocalSettings.Copies != 2 {
		t.Fatalf("conflict snapshots missing: %+v", lj.Conflict)
	}
	if lj.Conflict.ServerSettings == nil || lj.Conflict.ServerSettings.Copies != 5 {
		t.Fatalf("server snapshot missing: %+v", lj.Conflict)
	}
	if lj.SettingsOwner != contracts.OwnerPC {
		t.Fatalf("ownership must not transfer on conflict: %s", lj.SettingsOwner)
	}
	// While conflicted, print/settings are blocked.
	if _, err := e.SaveJobSettings(ctx, SaveSettingsInput{JobID: "job-3", Settings: settings}); appErrCode(err) != apperr.CodeConflict {
		t.Fatalf("expected sync conflict on save, got %v", err)
	}

	// Reconcile using local snapshot: server conflict mode off, claim+settings.
	fs.mu.Lock()
	fs.conflictOnBatch = false
	serverPrinter := fs.jobs["job-3"].PrinterID
	fs.mu.Unlock()
	fresh, err := e.ResolveConflict(ctx, ResolveConflictInput{JobID: "job-3", UseLocal: true})
	if err != nil {
		t.Fatalf("resolve local: %v", err)
	}
	if fresh.Local.SyncConflict || fresh.Local.Job.Settings.Copies != 2 {
		t.Fatalf("local reconciliation failed: %+v", fresh.Local)
	}
	fs.mu.Lock()
	srv := fs.jobs["job-3"]
	fs.mu.Unlock()
	if srv.Settings.Copies != 2 || srv.SyncConflict {
		t.Fatalf("server not reconciled with local snapshot: copies=%d conflict=%v printer=%v", srv.Settings.Copies, srv.SyncConflict, serverPrinter)
	}
	pending, _ := e.store.CountPendingEvents()
	if pending != 0 {
		t.Fatalf("pending events after resolution: %d", pending)
	}
}

func TestStartPrintOnlineUsesSnapshotAndCompleted(t *testing.T) {
	fs := newFakeServer(t)
	pdf := []byte("%PDF-1.4 online print test")
	fs.addQueuedJob("job-4", pdf)
	ad := newFakeAdapter()
	e := setupEnrolled(t, fs, ad)
	ctx := context.Background()
	_ = e.pullSync(ctx)

	// Open editor online claims atomically; settings update goes to server.
	v, err := e.OpenJob(ctx, "job-4")
	if err != nil {
		t.Fatalf("online open: %v", err)
	}
	if v.Local.SettingsOwner != contracts.OwnerPC {
		t.Fatalf("not claimed online: %s", v.Local.SettingsOwner)
	}
	settings := cloneSettings(v.Local.Job.Settings)
	settings.ColorMode = "color"
	v, err = e.SaveJobSettings(ctx, SaveSettingsInput{
		JobID: "job-4", ExpectedRevision: v.Local.Revision, PrinterKey: "cups:DCP-T510W",
		CapabilitiesHash: ad.caps.CapabilityHash, Settings: settings,
	})
	if err != nil {
		t.Fatalf("online save: %v", err)
	}
	if v.Local.Job.Settings.ColorMode != "color" {
		t.Fatalf("settings not saved")
	}
	// Print: creates server attempt before adapter submit, snapshot immutable.
	ad.setJobStates(adapter.JobQueued, adapter.JobCompleted)
	if _, err := e.StartPrint(ctx, PrintInput{JobID: "job-4"}); err != nil {
		t.Fatalf("start print: %v", err)
	}
	if ad.submitCount != 1 {
		t.Fatalf("submit count %d", ad.submitCount)
	}
	snap := ad.submissions[0].Settings
	if snap.ColorMode != "color" {
		t.Fatalf("snapshot settings wrong: %+v", snap)
	}
	e.pollAttemptsOnce(ctx)
	e.pollAttemptsOnce(ctx)
	lj, _, _ := e.store.GetJob("job-4")
	if lj.Status != contracts.JobCompleted {
		t.Fatalf("job not completed: %s", lj.Status)
	}
	fs.mu.Lock()
	att := fs.attempts["attempt-1"]
	final := fs.jobs["job-4"]
	fs.mu.Unlock()
	if att.Status != contracts.AttemptCompleted {
		t.Fatalf("server attempt not completed: %s", att.Status)
	}
	if att.SettingsSnapshot.ColorMode != "color" {
		t.Fatalf("immutable snapshot mismatch: %+v", att.SettingsSnapshot)
	}
	if final.Status != contracts.JobCompleted {
		t.Fatalf("server job not completed: %s", final.Status)
	}
}

func TestFailedPrintRequiresManualRetry(t *testing.T) {
	fs := newFakeServer(t)
	pdf := []byte("%PDF-1.4 failed attempt test")
	fs.addQueuedJob("job-5", pdf)
	ad := newFakeAdapter()
	e := setupEnrolled(t, fs, ad)
	ctx := context.Background()
	_ = e.pullSync(ctx)
	if _, err := e.OpenJob(ctx, "job-5"); err != nil {
		t.Fatalf("open: %v", err)
	}
	ad.setJobStates(adapter.JobFailed)
	if _, err := e.StartPrint(ctx, PrintInput{JobID: "job-5"}); err != nil {
		t.Fatalf("start print: %v", err)
	}
	e.pollAttemptsOnce(ctx)
	e.pollAttemptsOnce(ctx)
	lj, _, _ := e.store.GetJob("job-5")
	if lj.Status != contracts.JobFailed {
		t.Fatalf("expected failed, got %s", lj.Status)
	}
	if ad.submitCount != 1 {
		t.Fatalf("automatic retry happened: %d", ad.submitCount)
	}
	// Job remains printable only by explicit manual action, with a new attempt.
	view, err := e.GetJobView("job-5")
	if err != nil || !view.CanPrint {
		t.Fatalf("failed job should be manually printable: %v %+v", err, view.PrintBlockReason)
	}
	ad.setJobStates(adapter.JobCompleted)
	if _, err := e.StartPrint(ctx, PrintInput{JobID: "job-5"}); err != nil {
		t.Fatalf("manual retry: %v", err)
	}
	if ad.submitCount != 2 {
		t.Fatalf("manual retry submit count: %d", ad.submitCount)
	}
}

func TestCapabilityFailureUnpublishesAndBlocks(t *testing.T) {
	fs := newFakeServer(t)
	ad := newFakeAdapter()
	e := setupEnrolled(t, fs, ad)
	ctx := context.Background()
	key := "cups:DCP-T510W"

	if _, err := e.SetPrinterPublished(key, true); err != nil {
		t.Fatalf("publish usable printer: %v", err)
	}
	fs.mu.Lock()
	initialPublished := fs.printerPub[key]
	fs.mu.Unlock()
	if !initialPublished {
		t.Fatalf("usable printer was not pushed as published")
	}

	// Capability extraction failure must clear the snapshot and push the
	// queue as unpublished while preserving the operator's local preference.
	ad.mu.Lock()
	ad.failCaps = errors.New("spooler capability read failed")
	ad.mu.Unlock()
	if err := e.RefreshPrinters(ctx); err != nil {
		t.Fatalf("refresh with failed capabilities: %v", err)
	}
	p, ok, err := e.store.GetPrinter(key)
	if err != nil || !ok {
		t.Fatalf("get printer: %v ok=%v", err, ok)
	}
	if p.LastError == "" || p.Capabilities.Usable() || p.CapabilityHash != "" {
		t.Fatalf("failed capabilities were not cleared: %+v", p)
	}
	if !p.Published {
		t.Fatalf("local publication preference must be preserved")
	}
	fs.mu.Lock()
	pushedPublished := fs.printerPub[key]
	pushedCaps := fs.printerCaps[key]
	fs.mu.Unlock()
	if pushedPublished || pushedCaps.Usable() {
		t.Fatalf("unusable printer must not be pushed as published: published=%v caps=%+v", pushedPublished, pushedCaps)
	}
	views, err := e.ListPrinterViews()
	if err != nil || len(views) != 1 {
		t.Fatalf("printer views: %v len=%d", err, len(views))
	}
	if views[0].Available || views[0].StatusText != "Возможности драйвера недоступны" {
		t.Fatalf("unusable printer advertised as available: %+v", views[0])
	}
	if sel := e.selectablePrintersLocked(); len(sel) != 0 {
		t.Fatalf("unusable printer must not be selectable: %+v", sel)
	}
	if _, err := e.SetPrinterPublished(key, true); appErrCode(err) != apperr.CodePrinterUnavailable {
		t.Fatalf("expected publication rejection, got %v", err)
	}

	// A job assigned to the queue cannot be printed or configured.
	pdf := []byte("%PDF-1.4 capability failure job")
	fs.addQueuedJob("job-caps", pdf)
	if err := e.pullSync(ctx); err != nil {
		t.Fatalf("pull sync: %v", err)
	}
	if _, err := e.OpenJob(ctx, "job-caps"); err != nil {
		t.Fatalf("open job: %v", err)
	}
	view, err := e.GetJobView("job-caps")
	if err != nil {
		t.Fatalf("get job view: %v", err)
	}
	if view.CanPrint || !strings.Contains(view.PrintBlockReason, "возможности драйвера") {
		t.Fatalf("unusable printer still allows printing: can_print=%v reason=%q", view.CanPrint, view.PrintBlockReason)
	}
	if _, err := e.StartPrint(ctx, PrintInput{JobID: "job-caps"}); appErrCode(err) != apperr.CodePrinterUnavailable {
		t.Fatalf("expected print rejection, got %v", err)
	}
	ad.mu.Lock()
	submits := ad.submitCount
	ad.mu.Unlock()
	if submits != 0 {
		t.Fatalf("unexpected spooler submission: %d", submits)
	}

	// Once capabilities are readable again, the preserved desired flag
	// republishes the queue automatically.
	ad.mu.Lock()
	ad.failCaps = nil
	ad.mu.Unlock()
	if err := e.RefreshPrinters(ctx); err != nil {
		t.Fatalf("refresh after recovery: %v", err)
	}
	p, _, _ = e.store.GetPrinter(key)
	if p.LastError != "" || !p.Capabilities.Usable() {
		t.Fatalf("recovered capabilities not stored: %+v", p)
	}
	fs.mu.Lock()
	recoveredPublished := fs.printerPub[key]
	fs.mu.Unlock()
	if !recoveredPublished {
		t.Fatalf("recovered printer was not republished")
	}
}

func TestLocalExpiryDeletesFileAndQueuesExpired(t *testing.T) {
	fs := newFakeServer(t)
	pdf := []byte("%PDF-1.4 expiry test")
	fs.addQueuedJob("job-6", pdf)
	ad := newFakeAdapter()
	e := setupEnrolled(t, fs, ad)
	ctx := context.Background()
	_ = e.pullSync(ctx)
	lj, _, _ := e.store.GetJob("job-6")
	path := lj.PDFPath
	lj.ExpiresAt = time.Now().UTC().Add(-time.Minute)
	lj.Job.ExpiresAt = lj.ExpiresAt
	_ = e.store.SaveJob(lj)
	e.enforceLocalExpiry()
	after, _, _ := e.store.GetJob("job-6")
	if after.Status != contracts.JobExpired || after.Downloaded || !after.LocalDeleted || after.PDFPath != "" {
		t.Fatalf("expiry not applied correctly: %+v", after)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("expired file must be deleted")
	}
	events, _ := e.store.ListAllEvents(200)
	found := false
	for _, ev := range events {
		if ev.EventType == contracts.LocalEventExpiry {
			found = true
		}
	}
	if !found {
		t.Fatalf("expiry event not queued")
	}
}

var _ = store.LocalJob{}
