package integration

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"printsystem/contracts"
	"printsystem/server/internal/storage"
)

func jobFromView(t *testing.T, m map[string]any) contracts.Job {
	t.Helper()
	raw, _ := json.Marshal(m["job"])
	var j contracts.Job
	if err := json.Unmarshal(raw, &j); err != nil {
		t.Fatalf("decode job: %v", err)
	}
	return j
}

func TestEndToEndPrintFlow(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	dev := h.enrollDevice()
	caps := testCapabilities()
	printerID, capsHash := h.registerPrinter(dev, true, caps)
	userHdr := h.userHeaders(100)

	// Wrong device credential is rejected.
	bad := h.do("GET", "/api/v1/device/sync?cursor=0", nil, map[string]string{"X-PC-ID": dev.pcID, "X-PC-Credential": "wrong"})
	h.expectError(bad, 401, "UNAUTHORIZED")
	// Unauthenticated Mini App request is rejected.
	unauth := h.do("GET", "/api/v1/miniapp/printers", nil, nil)
	h.expectError(unauth, 401, "UNAUTHORIZED")

	// Published printer is visible with printer_name — pc_name data.
	r := h.do("GET", "/api/v1/miniapp/printers", nil, userHdr)
	if r.Status != 200 {
		t.Fatalf("printers: %d %s", r.Status, string(r.Body))
	}
	var plist struct {
		Items []struct {
			PrinterID        string `json:"printer_id"`
			PrinterName      string `json:"printer_name"`
			PCName           string `json:"pc_name"`
			PCStatus         string `json:"pc_status"`
			PrinterStatus    string `json:"printer_status"`
			CapabilitiesHash string `json:"capabilities_hash"`
		} `json:"items"`
	}
	_ = json.Unmarshal(r.Body, &plist)
	if len(plist.Items) != 1 || plist.Items[0].PrinterName != "Принтер кабинета" || plist.Items[0].PCName != "office-pc" || plist.Items[0].CapabilitiesHash != capsHash || plist.Items[0].PCStatus != "online" {
		t.Fatalf("unexpected printers: %s", string(r.Body))
	}

	job := h.createJob(100, "Отчёт.pdf", 3)
	if job.Status != contracts.JobAwaitingConfiguration || job.Revision != 1 {
		t.Fatalf("unexpected created job: %+v", job)
	}
	r = h.do("GET", "/api/v1/miniapp/jobs/"+job.ID, nil, userHdr)
	if r.Status != 200 {
		t.Fatalf("get job: %d %s", r.Status, string(r.Body))
	}
	view := r.json(t)
	if view["editable"] != true || view["status"] != "awaiting_configuration" {
		t.Fatalf("unexpected job view: %s", string(r.Body))
	}

	// Another user cannot see the job.
	otherHdr := h.userHeaders(101)
	h.expectError(h.do("GET", "/api/v1/miniapp/jobs/"+job.ID, nil, otherHdr), 404, "NOT_FOUND")

	// Invalid settings are rejected by capability validation.
	good := defaultSettings(caps)
	badSettings := good
	badSettings.Copies = 9999
	r = h.do("PUT", "/api/v1/miniapp/jobs/"+job.ID+"/settings", map[string]any{
		"expected_revision": 1, "printer_id": printerID, "capabilities_hash": capsHash, "settings": badSettings,
	}, userHdr)
	h.expectError(r, 400, "VALIDATION_ERROR")
	// Stale capability hash is rejected with fresh snapshot details.
	r = h.do("PUT", "/api/v1/miniapp/jobs/"+job.ID+"/settings", map[string]any{
		"expected_revision": 1, "printer_id": printerID, "capabilities_hash": "sha256:stale", "settings": good,
	}, userHdr)
	h.expectError(r, 409, "CAPABILITIES_STALE")
	if !strings.Contains(string(r.Body), "capabilities") {
		t.Fatalf("CAPABILITIES_STALE must include fresh capabilities: %s", string(r.Body))
	}
	// Stale expected_revision is rejected.
	r = h.do("PUT", "/api/v1/miniapp/jobs/"+job.ID+"/settings", map[string]any{
		"expected_revision": 99, "printer_id": printerID, "capabilities_hash": capsHash, "settings": good,
	}, userHdr)
	h.expectError(r, 409, "REVISION_CONFLICT")

	// Valid settings: 2 copies, pages 1-2, monochrome.
	valid := good
	valid.Copies = 2
	valid.Pages = contracts.PagesSpec{Mode: "ranges", Ranges: []contracts.PageRange{{From: 1, To: 2}}}
	r = h.do("PUT", "/api/v1/miniapp/jobs/"+job.ID+"/settings", map[string]any{
		"expected_revision": 1, "printer_id": printerID, "capabilities_hash": capsHash, "settings": valid,
	}, userHdr)
	if r.Status != 200 {
		t.Fatalf("settings: %d %s", r.Status, string(r.Body))
	}
	view = r.json(t)
	if view["revision"].(float64) != 2 || view["settings"].(map[string]any)["copies"].(float64) != 2 {
		t.Fatalf("unexpected view after settings: %s", string(r.Body))
	}
	// Preview works before confirmation.
	req, _ := http.NewRequest("GET", h.srv.URL+"/api/v1/miniapp/jobs/"+job.ID+"/preview", nil)
	req.Header.Set("Authorization", userHdr["Authorization"])
	pr, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	previewBytes, _ := io.ReadAll(pr.Body)
	pr.Body.Close()
	if pr.StatusCode != 200 || pr.Header.Get("Content-Type") != "application/pdf" || !strings.HasPrefix(string(previewBytes), "%PDF-1.4") {
		t.Fatalf("preview failed: status=%d ct=%s", pr.StatusCode, pr.Header.Get("Content-Type"))
	}

	// Confirm (idempotent) -> queued, revision 3.
	confirmBody := map[string]any{"expected_revision": 2, "idempotency_key": "confirm-key-1"}
	r = h.do("POST", "/api/v1/miniapp/jobs/"+job.ID+"/confirm", confirmBody, userHdr)
	if r.Status != 200 {
		t.Fatalf("confirm: %d %s", r.Status, string(r.Body))
	}
	view = r.json(t)
	j := jobFromView(t, view)
	if j.Status != contracts.JobQueued || j.Revision != 3 || j.SettingsOwner != contracts.OwnerTelegram {
		t.Fatalf("unexpected job after confirm: %+v", j)
	}
	r = h.do("POST", "/api/v1/miniapp/jobs/"+job.ID+"/confirm", confirmBody, userHdr)
	if r.Status != 200 {
		t.Fatalf("confirm replay: %d %s", r.Status, string(r.Body))
	}
	if jr := jobFromView(t, r.json(t)); jr.Revision != 3 || jr.Status != contracts.JobQueued {
		t.Fatalf("confirm replay must be idempotent: %+v", jr)
	}
	// Preferences were saved on confirm.
	var prefCopies int
	if err := h.pool.QueryRow(ctx, `SELECT (settings->>'copies')::int FROM user_printer_preferences WHERE user_telegram_id=100 AND printer_id=$1`, printerID).Scan(&prefCopies); err != nil || prefCopies != 2 {
		t.Fatalf("preferences not saved: copies=%d err=%v", prefCopies, err)
	}

	// Outbox delivers the job card with an "Изменить" Mini App button.
	h.drainOutbox()
	calls := h.tg.take()
	foundCard := false
	for _, c := range calls {
		if c["method"] == "sendMessage" {
			params := c["params"].(map[string]any)
			text, _ := params["text"].(string)
			raw, _ := json.Marshal(params["reply_markup"])
			if strings.Contains(text, "Отчёт.pdf") && strings.Contains(string(raw), "Изменить") && strings.Contains(string(raw), "job="+job.ID) {
				foundCard = true
			}
		}
	}
	if !foundCard {
		t.Fatalf("job card with Изменить button was not sent; calls=%v", calls)
	}
	var msgID *int64
	_ = h.pool.QueryRow(ctx, `SELECT telegram_message_id FROM print_jobs WHERE id=$1`, job.ID).Scan(&msgID)
	if msgID == nil || *msgID <= 0 {
		t.Fatalf("telegram_message_id was not stored: %v", msgID)
	}

	// Device sync returns job.available event and the active job.
	r = h.do("GET", "/api/v1/device/sync?cursor=0", nil, dev.header)
	if r.Status != 200 {
		t.Fatalf("device sync: %d %s", r.Status, string(r.Body))
	}
	var syncOut struct {
		Cursor int64                   `json:"cursor"`
		Events []contracts.DeviceEvent `json:"events"`
		Jobs   []contracts.Job         `json:"jobs"`
	}
	_ = json.Unmarshal(r.Body, &syncOut)
	if syncOut.Cursor <= 0 || len(syncOut.Jobs) != 1 || syncOut.Jobs[0].ID != job.ID {
		t.Fatalf("unexpected device sync: %s", string(r.Body))
	}
	hasAvailable := false
	for _, e := range syncOut.Events {
		if e.Type == contracts.EventJobAvailable && e.JobID == job.ID {
			hasAvailable = true
		}
	}
	if !hasAvailable {
		t.Fatalf("job.available event missing: %+v", syncOut.Events)
	}

	// Content download matches the stored PDF hash.
	creq, _ := http.NewRequest("GET", h.srv.URL+"/api/v1/device/jobs/"+job.ID+"/content", nil)
	for k, v := range dev.header {
		creq.Header.Set(k, v)
	}
	cres, err := http.DefaultClient.Do(creq)
	if err != nil {
		t.Fatal(err)
	}
	content, _ := io.ReadAll(cres.Body)
	cres.Body.Close()
	if cres.StatusCode != 200 || cres.Header.Get("X-PDF-SHA256") != j.PDFSHA256 || len(content) == 0 {
		t.Fatalf("content failed: status=%d sha=%s want=%s", cres.StatusCode, cres.Header.Get("X-PDF-SHA256"), j.PDFSHA256)
	}
	keyBeforeReceived := *j.PDFStorageKey
	if _, err := h.store.ReadAll(keyBeforeReceived); err != nil {
		t.Fatalf("stored pdf missing: %v", err)
	}

	// WS handshake: connected + event on printer rename.
	wsCtx, wsCancel := context.WithTimeout(ctx, 5*time.Second)
	defer wsCancel()
	wsURL := "ws" + strings.TrimPrefix(h.srv.URL, "http") + "/api/v1/device/ws"
	conn, _, err := websocket.Dial(wsCtx, wsURL, &websocket.DialOptions{HTTPHeader: http.Header{
		"X-PC-ID": {dev.pcID}, "X-PC-Credential": {dev.cred},
	}})
	if err != nil {
		t.Fatalf("ws dial: %v", err)
	}
	_, hello, err := conn.Read(wsCtx)
	if err != nil || !strings.Contains(string(hello), "connected") {
		t.Fatalf("ws hello: %v %s", err, string(hello))
	}
	if _, err := h.devSvc.RenameNode(ctx, 1, dev.pcID, "Кабинет 101", time.Now().UTC()); err != nil {
		t.Fatalf("rename: %v", err)
	}
	_, evtMsg, err := conn.Read(wsCtx)
	if err != nil || !strings.Contains(string(evtMsg), "printer.refresh") {
		t.Fatalf("ws event: %v %s", err, string(evtMsg))
	}
	conn.Close(websocket.StatusNormalClosure, "bye")

	// Received ACK (idempotent).
	recvBody := map[string]any{
		"idempotency_key": "recv-key-1", "revision": 3, "pdf_sha256": j.PDFSHA256, "local_storage_confirmed": true,
	}
	r = h.do("POST", "/api/v1/device/jobs/"+job.ID+"/received", recvBody, dev.header)
	if r.Status != 200 {
		t.Fatalf("received: %d %s", r.Status, string(r.Body))
	}
	var recvJob contracts.Job
	_ = json.Unmarshal(r.Body, &recvJob)
	if recvJob.Status != contracts.JobReceived || recvJob.Revision != 4 || recvJob.SettingsOwner != contracts.OwnerTelegram || recvJob.PCReceivedAt == nil {
		t.Fatalf("unexpected job after received: %+v", recvJob)
	}
	r = h.do("POST", "/api/v1/device/jobs/"+job.ID+"/received", recvBody, dev.header)
	if r.Status != 200 {
		t.Fatalf("received replay: %d %s", r.Status, string(r.Body))
	}
	recvJob = contracts.Job{}
	_ = json.Unmarshal(r.Body, &recvJob)
	if recvJob.Revision != 4 {
		t.Fatalf("received replay changed revision: %+v", recvJob)
	}
	h.drainOutbox()
	calls = h.tg.take()
	gotReceivedNotify := false
	for _, c := range calls {
		if c["method"] == "sendMessage" {
			params := c["params"].(map[string]any)
			if txt, _ := params["text"].(string); strings.Contains(txt, "ПК получил задание") {
				gotReceivedNotify = true
			}
		}
	}
	if !gotReceivedNotify {
		t.Fatalf("received notification not sent: %v", calls)
	}

	// User cannot delete a received job.
	h.expectError(h.do("DELETE", "/api/v1/miniapp/jobs/"+job.ID, nil, userHdr), 409, "JOB_TERMINAL")

	// Claim transfers ownership atomically; no Telegram edit possible afterwards.
	r = h.do("POST", "/api/v1/device/jobs/"+job.ID+"/claim", map[string]any{
		"expected_revision": 4, "idempotency_key": "claim-key-1",
	}, dev.header)
	if r.Status != 200 {
		t.Fatalf("claim: %d %s", r.Status, string(r.Body))
	}
	var claimed contracts.Job
	_ = json.Unmarshal(r.Body, &claimed)
	if claimed.SettingsOwner != contracts.OwnerPC || claimed.Revision != 5 || claimed.PCClaimedAt == nil {
		t.Fatalf("unexpected claimed job: %+v", claimed)
	}
	r = h.do("POST", "/api/v1/device/jobs/"+job.ID+"/claim", map[string]any{
		"expected_revision": 4, "idempotency_key": "claim-key-1",
	}, dev.header)
	if r.Status != 200 {
		t.Fatalf("claim replay: %d %s", r.Status, string(r.Body))
	}
	_ = json.Unmarshal(r.Body, &claimed)
	if claimed.Revision != 5 {
		t.Fatalf("claim replay changed revision: %+v", claimed)
	}
	r = h.do("PUT", "/api/v1/miniapp/jobs/"+job.ID+"/settings", map[string]any{
		"expected_revision": 5, "printer_id": printerID, "capabilities_hash": capsHash, "settings": valid,
	}, userHdr)
	h.expectError(r, 409, "CONTROL_ALREADY_TRANSFERRED")
	r = h.do("GET", "/api/v1/miniapp/jobs/"+job.ID, nil, userHdr)
	if r.Status != 200 {
		t.Fatalf("miniapp get job after claim: %d", r.Status)
	}
	view = r.json(t)
	if view["editable"] != false || view["edit_block_reason"] != "CONTROL_ALREADY_TRANSFERRED" {
		t.Fatalf("expected non-editable view after claim: %s", string(r.Body))
	}

	// Device settings update on the claimed job.
	valid3 := valid
	valid3.Copies = 3
	r = h.do("PUT", "/api/v1/device/jobs/"+job.ID+"/settings", map[string]any{
		"expected_revision": 5, "printer_id": printerID, "capabilities_hash": capsHash, "settings": valid3,
	}, dev.header)
	if r.Status != 200 {
		t.Fatalf("device settings: %d %s", r.Status, string(r.Body))
	}
	var devJob contracts.Job
	_ = json.Unmarshal(r.Body, &devJob)
	if devJob.Revision != 6 || devJob.Settings.Copies != 3 {
		t.Fatalf("unexpected device job: %+v", devJob)
	}

	// Create attempt (idempotent, no duplicate physical print).
	attBody := map[string]any{"idempotency_key": "attempt-key-1", "printer_id": printerID}
	r = h.do("POST", "/api/v1/device/jobs/"+job.ID+"/attempts", attBody, dev.header)
	if r.Status != 201 {
		t.Fatalf("create attempt: %d %s", r.Status, string(r.Body))
	}
	var attOut struct {
		Attempt contracts.PrintAttempt `json:"attempt"`
		Job     contracts.Job          `json:"job"`
	}
	_ = json.Unmarshal(r.Body, &attOut)
	if attOut.Attempt.Status != contracts.AttemptStarting || attOut.Attempt.AttemptNo != 1 || attOut.Job.Status != contracts.JobPrinting || attOut.Job.Revision != 7 {
		t.Fatalf("unexpected attempt creation: %s", string(r.Body))
	}
	if attOut.Attempt.SettingsSnapshot.Copies != 3 || attOut.Attempt.PrinterID != printerID {
		t.Fatalf("attempt snapshot must be immutable copy of validated settings: %+v", attOut.Attempt.SettingsSnapshot)
	}
	r = h.do("POST", "/api/v1/device/jobs/"+job.ID+"/attempts", attBody, dev.header)
	if r.Status != 201 {
		t.Fatalf("create attempt replay: %d %s", r.Status, string(r.Body))
	}
	var attOut2 struct {
		Attempt contracts.PrintAttempt `json:"attempt"`
	}
	_ = json.Unmarshal(r.Body, &attOut2)
	if attOut2.Attempt.ID != attOut.Attempt.ID {
		t.Fatalf("idempotent attempt replay created a new attempt")
	}
	var count int
	_ = h.pool.QueryRow(ctx, `SELECT count(*) FROM print_attempts WHERE job_id=$1`, job.ID).Scan(&count)
	if count != 1 {
		t.Fatalf("expected exactly 1 attempt, got %d", count)
	}
	// A second attempt with a different key while printing is rejected (no automatic retry).
	h.expectError(h.do("POST", "/api/v1/device/jobs/"+job.ID+"/attempts", map[string]any{"idempotency_key": "attempt-key-2"}, dev.header), 409, "ATTEMPT_ACTIVE")

	// PATCH submitted with OS job id.
	attemptID := attOut.Attempt.ID
	r = h.do("PATCH", "/api/v1/device/jobs/"+job.ID+"/attempts/"+attemptID, map[string]any{
		"status": "submitted", "os_job_id": "DCP-T510W-42", "submitted_at": time.Now().UTC(),
	}, dev.header)
	if r.Status != 200 {
		t.Fatalf("patch submitted: %d %s", r.Status, string(r.Body))
	}
	var patchOut struct {
		Attempt contracts.PrintAttempt `json:"attempt"`
		Job     contracts.Job          `json:"job"`
	}
	_ = json.Unmarshal(r.Body, &patchOut)
	if patchOut.Attempt.Status != contracts.AttemptSubmitted || patchOut.Attempt.OSJobID == nil || *patchOut.Attempt.OSJobID != "DCP-T510W-42" {
		t.Fatalf("unexpected submitted attempt: %+v", patchOut.Attempt)
	}

	// PATCH completed -> job completed, files deleted, notifications sent.
	r = h.do("PATCH", "/api/v1/device/jobs/"+job.ID+"/attempts/"+attemptID, map[string]any{
		"status": "completed", "finished_at": time.Now().UTC(), "raw_status": map[string]any{"cups_state": "completed"},
	}, dev.header)
	if r.Status != 200 {
		t.Fatalf("patch completed: %d %s", r.Status, string(r.Body))
	}
	_ = json.Unmarshal(r.Body, &patchOut)
	if patchOut.Attempt.Status != contracts.AttemptCompleted || patchOut.Job.Status != contracts.JobCompleted || patchOut.Job.Revision != 8 || patchOut.Job.DeletedAt == nil {
		t.Fatalf("unexpected completed job: %+v / %+v", patchOut.Attempt, patchOut.Job)
	}
	var srcKey, pdfKey *string
	_ = h.pool.QueryRow(ctx, `SELECT source_storage_key, pdf_storage_key FROM print_jobs WHERE id=$1`, job.ID).Scan(&srcKey, &pdfKey)
	if srcKey != nil || pdfKey != nil {
		t.Fatalf("storage keys must be cleared after completion")
	}
	if _, err := h.store.ReadAll(keyBeforeReceived); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("pdf file must be deleted after completion, got %v", err)
	}
	var cleanupDone int
	_ = h.pool.QueryRow(ctx, `SELECT count(*) FROM file_cleanup WHERE storage_key=$1 AND deleted_at IS NOT NULL`, keyBeforeReceived).Scan(&cleanupDone)
	if cleanupDone != 1 {
		t.Fatalf("file_cleanup row not marked deleted: %d", cleanupDone)
	}
	// Repeating the same terminal PATCH is idempotent.
	r = h.do("PATCH", "/api/v1/device/jobs/"+job.ID+"/attempts/"+attemptID, map[string]any{"status": "completed"}, dev.header)
	if r.Status != 200 {
		t.Fatalf("repeat completed patch: %d %s", r.Status, string(r.Body))
	}
	// Preview no longer available.
	h.expectError(h.do("GET", "/api/v1/miniapp/jobs/"+job.ID+"/preview", nil, userHdr), 404, "NOT_FOUND")
	h.drainOutbox()
	calls = h.tg.take()
	gotCompleted := false
	for _, c := range calls {
		if c["method"] == "sendMessage" {
			if txt, _ := c["params"].(map[string]any)["text"].(string); strings.Contains(txt, "спулером") {
				gotCompleted = true
			}
		}
	}
	if !gotCompleted {
		t.Fatalf("completed notification not sent: %v", calls)
	}
	// Completed job disappears from active jobs in sync.
	r = h.do("GET", "/api/v1/device/sync?cursor=0", nil, dev.header)
	var sync2 struct {
		Jobs []contracts.Job `json:"jobs"`
	}
	_ = json.Unmarshal(r.Body, &sync2)
	for _, jj := range sync2.Jobs {
		if jj.ID == job.ID {
			t.Fatalf("completed job must not be in active sync jobs")
		}
	}
	// Event journal has the expected ordering.
	rows, err := h.pool.Query(ctx, `SELECT event_type FROM print_job_events WHERE job_id=$1 ORDER BY id`, job.ID)
	if err != nil {
		t.Fatal(err)
	}
	var events []string
	for rows.Next() {
		var e string
		_ = rows.Scan(&e)
		events = append(events, e)
	}
	rows.Close()
	want := []string{"created", "settings_updated", "confirmed", "received", "settings_owner_changed", "settings_updated", "attempt_started", "completed"}
	if strings.Join(events, ",") != strings.Join(want, ",") {
		t.Fatalf("unexpected job events: %v want %v", events, want)
	}
}
