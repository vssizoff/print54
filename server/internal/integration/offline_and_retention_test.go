package integration

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"printsystem/contracts"
	"printsystem/server/internal/storage"
)

func batchResult(t *testing.T, r resp) map[string]any {
	t.Helper()
	if r.Status != 200 {
		t.Fatalf("batch failed: %d %s", r.Status, string(r.Body))
	}
	m := r.json(t)
	res, _ := m["results"].([]any)
	if len(res) == 0 {
		t.Fatalf("no batch results: %s", string(r.Body))
	}
	out, _ := res[0].(map[string]any)
	return out
}

func (h *harness) receivedJob(dev deviceEnv, userHdr map[string]string, jobID, printerID, capsHash string, caps contracts.PrinterCapabilities, mutate func(*contracts.PrintSettings)) contracts.Job {
	h.t.Helper()
	job := h.configureJob(userHdr, jobID, printerID, capsHash, caps, mutate)
	r := h.do("POST", "/api/v1/device/jobs/"+job.ID+"/received", map[string]any{
		"idempotency_key": "recv-" + job.ID, "revision": job.Revision,
		"pdf_sha256": job.PDFSHA256, "local_storage_confirmed": true,
	}, dev.header)
	if r.Status != 200 {
		h.t.Fatalf("received failed: %d %s", r.Status, string(r.Body))
	}
	var out contracts.Job
	_ = json.Unmarshal(r.Body, &out)
	if out.Status != contracts.JobReceived {
		h.t.Fatalf("expected received status, got %+v", out)
	}
	return out
}

func TestOfflineRevisionConflictAndIdempotentEventBatch(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	dev := h.enrollDevice()
	caps := testCapabilities()
	printerID, capsHash := h.registerPrinter(dev, true, caps)
	userHdr := h.userHeaders(100)
	job := h.createJob(100, "Офлайн.pdf", 4)
	received := h.receivedJob(dev, userHdr, job.ID, printerID, capsHash, caps, func(s *contracts.PrintSettings) { s.Copies = 2 })
	if received.Revision != 4 || received.Settings.Copies != 2 {
		t.Fatalf("unexpected received job: rev=%d copies=%d", received.Revision, received.Settings.Copies)
	}

	// Stale offline claim (base_revision=3 while server is at 4): conflict,
	// no ownership transfer, both snapshots stored in result and journal.
	localClaim := received.Settings
	localClaim.Copies = 5
	claimEv := contracts.LocalOutboxEvent{
		EventID: "evt-offline-claim-1", IdempotencyKey: "offline-claim-key-1", JobID: job.ID,
		EventType: contracts.LocalEventClaim, OccurredAt: time.Now().UTC(), Revision: 3, BaseRevision: 3,
		Payload: map[string]any{
			"local_settings": localClaim, "printer_id": printerID, "local_printer_id": printerID,
		},
	}
	res := batchResult(t, h.do("POST", "/api/v1/device/events/batch", map[string]any{"events": []any{claimEv}}, dev.header))
	if res["status"] != "conflict" || res["code"] != "OFFLINE_REVISION_CONFLICT" {
		t.Fatalf("expected offline conflict, got %v", res)
	}
	conf, _ := res["conflict"].(map[string]any)
	if conf == nil {
		t.Fatalf("conflict details missing: %v", res)
	}
	if conf["base_revision"].(float64) != 3 || conf["server_revision"].(float64) != 4 {
		t.Fatalf("revision fields wrong: %v", conf)
	}
	if conf["server_owner"] != "telegram" || conf["server_printer_id"] != printerID || conf["local_printer_id"] != printerID {
		t.Fatalf("owner/printer fields wrong: %v", conf)
	}
	confLocal, _ := conf["local_settings"].(map[string]any)
	confServer, _ := conf["server_settings"].(map[string]any)
	if confLocal == nil || confLocal["copies"].(float64) != 5 || confServer == nil || confServer["copies"].(float64) != 2 {
		t.Fatalf("conflict snapshots wrong: %v", conf)
	}

	var owner string
	var revision int64
	var syncConflict bool
	var copies int
	if err := h.pool.QueryRow(ctx, `SELECT settings_owner, revision, sync_conflict, (settings->>'copies')::int FROM print_jobs WHERE id=$1`, job.ID).Scan(&owner, &revision, &syncConflict, &copies); err != nil {
		t.Fatal(err)
	}
	if owner != "telegram" || revision != 4 || !syncConflict || copies != 2 {
		t.Fatalf("conflict must not overwrite server state or transfer owner: owner=%s rev=%d conflict=%v copies=%d", owner, revision, syncConflict, copies)
	}
	var evCount int
	var evLocalPrinter, evLocalCopies, evServerCopies string
	if err := h.pool.QueryRow(ctx, `SELECT count(*) FROM print_job_events WHERE job_id=$1 AND event_type='offline_revision_conflict'`, job.ID).Scan(&evCount); err != nil {
		t.Fatal(err)
	}
	if evCount != 1 {
		t.Fatalf("expected 1 conflict event, got %d", evCount)
	}
	if err := h.pool.QueryRow(ctx, `SELECT COALESCE(payload->>'local_printer_id',''), COALESCE(payload->'local_settings'->>'copies',''), COALESCE(payload->'server_settings'->>'copies','')
		FROM print_job_events WHERE job_id=$1 AND event_type='offline_revision_conflict' ORDER BY id DESC LIMIT 1`, job.ID).Scan(&evLocalPrinter, &evLocalCopies, &evServerCopies); err != nil {
		t.Fatal(err)
	}
	if evLocalPrinter != printerID || evLocalCopies != "5" || evServerCopies != "2" {
		t.Fatalf("journal conflict event missing snapshots: printer=%q local=%q server=%q", evLocalPrinter, evLocalCopies, evServerCopies)
	}

	// Duplicate event replay returns duplicate_conflict with the same payload and
	// does not create another journal row or bump revision.
	dup := batchResult(t, h.do("POST", "/api/v1/device/events/batch", map[string]any{"events": []any{claimEv}}, dev.header))
	if dup["status"] != "duplicate_conflict" || dup["code"] != "OFFLINE_REVISION_CONFLICT" {
		t.Fatalf("expected duplicate_conflict, got %v", dup)
	}
	dupConf, _ := dup["conflict"].(map[string]any)
	if dupConf == nil || dupConf["server_revision"].(float64) != 4 {
		t.Fatalf("duplicate conflict details lost: %v", dup)
	}
	var evCount2 int
	_ = h.pool.QueryRow(ctx, `SELECT count(*) FROM print_job_events WHERE job_id=$1 AND event_type='offline_revision_conflict'`, job.ID).Scan(&evCount2)
	_ = h.pool.QueryRow(ctx, `SELECT revision FROM print_jobs WHERE id=$1`, job.ID).Scan(&revision)
	if evCount2 != 1 || revision != 4 {
		t.Fatalf("duplicate replay changed state: events=%d rev=%d", evCount2, revision)
	}

	// Stale offline settings update also conflicts, returns local Settings
	// directly (not wrapped in event payload), and records printer IDs.
	localSettings := received.Settings
	localSettings.Copies = 7
	settingsEv := contracts.LocalOutboxEvent{
		EventID: "evt-offline-settings-1", IdempotencyKey: "offline-settings-key-1", JobID: job.ID,
		EventType: contracts.LocalEventSettingsChanged, OccurredAt: time.Now().UTC(), Revision: 3, BaseRevision: 3,
		Payload: map[string]any{
			"settings": localSettings, "printer_id": printerID, "local_printer_id": printerID, "capabilities_hash": capsHash,
		},
	}
	res = batchResult(t, h.do("POST", "/api/v1/device/events/batch", map[string]any{"events": []any{settingsEv}}, dev.header))
	if res["status"] != "conflict" || res["code"] != "OFFLINE_REVISION_CONFLICT" {
		t.Fatalf("expected settings conflict, got %v", res)
	}
	conf, _ = res["conflict"].(map[string]any)
	confLocal, _ = conf["local_settings"].(map[string]any)
	confServer, _ = conf["server_settings"].(map[string]any)
	if confLocal == nil || confLocal["copies"].(float64) != 7 || confLocal["settings"] != nil {
		t.Fatalf("local_settings must be a PrintSettings snapshot, got %v", conf["local_settings"])
	}
	if confServer == nil || confServer["copies"].(float64) != 2 {
		t.Fatalf("server snapshot wrong: %v", conf["server_settings"])
	}
	if conf["local_printer_id"] != printerID || conf["server_printer_id"] != printerID || conf["server_owner"] != "telegram" {
		t.Fatalf("settings conflict metadata wrong: %v", conf)
	}
	var evCount3 int
	_ = h.pool.QueryRow(ctx, `SELECT count(*) FROM print_job_events WHERE job_id=$1 AND event_type='offline_revision_conflict'`, job.ID).Scan(&evCount3)
	if evCount3 != 2 {
		t.Fatalf("expected second conflict journal event, got %d", evCount3)
	}
	dup2 := batchResult(t, h.do("POST", "/api/v1/device/events/batch", map[string]any{"events": []any{settingsEv}}, dev.header))
	if dup2["status"] != "duplicate_conflict" {
		t.Fatalf("expected duplicate_conflict for settings event, got %v", dup2)
	}

	// Reconciliation: PC explicitly claims using the current revision; conflict
	// clears and ownership moves to PC.
	r := h.do("POST", "/api/v1/device/jobs/"+job.ID+"/claim", map[string]any{
		"expected_revision": 4, "idempotency_key": "resolve-conflict-claim-1",
	}, dev.header)
	if r.Status != 200 {
		t.Fatalf("reconciliation claim: %d %s", r.Status, string(r.Body))
	}
	var reconciled contracts.Job
	_ = json.Unmarshal(r.Body, &reconciled)
	if reconciled.SettingsOwner != contracts.OwnerPC || reconciled.Revision != 5 || reconciled.SyncConflict {
		t.Fatalf("unexpected reconciled job: %+v", reconciled)
	}

	// A fresh offline settings event based on revision 5 is accepted once and
	// replayed idempotently as duplicate_accepted.
	nextSettings := reconciled.Settings
	nextSettings.Copies = 9
	okEv := contracts.LocalOutboxEvent{
		EventID: "evt-offline-settings-ok", IdempotencyKey: "offline-settings-key-ok", JobID: job.ID,
		EventType: contracts.LocalEventSettingsChanged, OccurredAt: time.Now().UTC(), Revision: 5, BaseRevision: 5,
		Payload: map[string]any{
			"settings": nextSettings, "printer_id": printerID, "local_printer_id": printerID, "capabilities_hash": capsHash,
		},
	}
	res = batchResult(t, h.do("POST", "/api/v1/device/events/batch", map[string]any{"events": []any{okEv}}, dev.header))
	if res["status"] != "accepted" {
		t.Fatalf("expected accepted offline settings, got %v", res)
	}
	dup3 := batchResult(t, h.do("POST", "/api/v1/device/events/batch", map[string]any{"events": []any{okEv}}, dev.header))
	if dup3["status"] != "duplicate_accepted" {
		t.Fatalf("expected duplicate_accepted, got %v", dup3)
	}
	var finalRev int64
	var finalCopies int
	_ = h.pool.QueryRow(ctx, `SELECT revision, (settings->>'copies')::int FROM print_jobs WHERE id=$1`, job.ID).Scan(&finalRev, &finalCopies)
	if finalRev != 6 || finalCopies != 9 {
		t.Fatalf("offline settings not applied once: rev=%d copies=%d", finalRev, finalCopies)
	}
	var settingsEvents int
	_ = h.pool.QueryRow(ctx, `SELECT count(*) FROM print_job_events WHERE job_id=$1 AND event_type='settings_updated' AND revision=6`, job.ID).Scan(&settingsEvents)
	if settingsEvents != 1 {
		t.Fatalf("duplicate accepted event applied twice: %d", settingsEvents)
	}
}

func TestTelegramEditLeaseFreeze(t *testing.T) {
	h := newHarness(t)
	dev := h.enrollDevice()
	caps := testCapabilities()
	printerID, capsHash := h.registerPrinter(dev, true, caps)
	userHdr := h.userHeaders(100)
	job := h.createJob(100, "Аренда.pdf", 2)
	received := h.receivedJob(dev, userHdr, job.ID, printerID, capsHash, caps, func(s *contracts.PrintSettings) { s.Copies = 1 })

	// Heartbeat refreshes the connection lease: Telegram editing is allowed
	// while the PC is reachable.
	r := h.do("POST", "/api/v1/device/heartbeat", map[string]any{"agent_version": "test", "service_status": "online"}, dev.header)
	if r.Status != 200 {
		t.Fatalf("heartbeat: %d %s", r.Status, string(r.Body))
	}
	r = h.do("GET", "/api/v1/miniapp/jobs/"+job.ID, nil, userHdr)
	view := r.json(t)
	if view["editable"] != true || view["edit_block_reason"] != nil {
		t.Fatalf("expected editable job while lease active: %s", string(r.Body))
	}
	settings := received.Settings
	settings.Copies = 3
	r = h.do("PUT", "/api/v1/miniapp/jobs/"+job.ID+"/settings", map[string]any{
		"expected_revision": received.Revision, "printer_id": printerID, "capabilities_hash": capsHash, "settings": settings,
	}, userHdr)
	if r.Status != 200 {
		t.Fatalf("miniapp edit with active lease: %d %s", r.Status, string(r.Body))
	}

	// Lease expired (PC offline/uncertain): Telegram edits are frozen to avoid
	// overwriting offline PC changes.
	if _, err := h.pool.Exec(context.Background(), `UPDATE print_nodes SET lease_until=$2 WHERE id=$1`, dev.pcID, time.Now().UTC().Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	settings.Copies = 4
	h.expectError(h.do("PUT", "/api/v1/miniapp/jobs/"+job.ID+"/settings", map[string]any{
		"expected_revision": 5, "printer_id": printerID, "capabilities_hash": capsHash, "settings": settings,
	}, userHdr), 409, "PC_UNAVAILABLE")
	r = h.do("GET", "/api/v1/miniapp/jobs/"+job.ID, nil, userHdr)
	view = r.json(t)
	if view["editable"] != false || view["edit_block_reason"] != "PC_UNAVAILABLE" {
		t.Fatalf("expected edit freeze on expired lease: %s", string(r.Body))
	}
	// Lease timestamps missing (uncertain owner) also freeze Telegram edits.
	if _, err := h.pool.Exec(context.Background(), `UPDATE print_nodes SET lease_until=NULL WHERE id=$1`, dev.pcID); err != nil {
		t.Fatal(err)
	}
	h.expectError(h.do("PUT", "/api/v1/miniapp/jobs/"+job.ID+"/settings", map[string]any{
		"expected_revision": 5, "printer_id": printerID, "capabilities_hash": capsHash, "settings": settings,
	}, userHdr), 409, "PC_UNAVAILABLE")
}

func TestExpiryWarningExpiryAndHistoryCleanup(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	dev := h.enrollDevice()
	caps := testCapabilities()
	printerID, capsHash := h.registerPrinter(dev, true, caps)
	userHdr := h.userHeaders(100)
	job := h.createJob(100, "Срочно.pdf", 2)
	// Configure printer (assigns PC) but do not confirm.
	settings := defaultSettings(caps)
	settings.Copies = 1
	r := h.do("PUT", "/api/v1/miniapp/jobs/"+job.ID+"/settings", map[string]any{
		"expected_revision": 1, "printer_id": printerID, "capabilities_hash": capsHash, "settings": settings,
	}, userHdr)
	if r.Status != 200 {
		t.Fatalf("configure: %d %s", r.Status, string(r.Body))
	}
	var pdfKey *string
	_ = h.pool.QueryRow(ctx, `SELECT pdf_storage_key FROM print_jobs WHERE id=$1`, job.ID).Scan(&pdfKey)
	if pdfKey == nil {
		t.Fatalf("pdf key missing")
	}
	base := time.Now().UTC().Truncate(time.Second)
	clock := base
	h.jobsSvc.WithClock(func() time.Time { return clock })
	// Expires in 12 hours -> inside the 24h warning window.
	if _, err := h.pool.Exec(ctx, `UPDATE print_jobs SET expires_at=$2 WHERE id=$1`, job.ID, base.Add(12*time.Hour)); err != nil {
		t.Fatal(err)
	}
	h.tg.take()
	h.jobsSvc.RunRetentionOnce(ctx)
	h.drainOutbox()
	var warningSent *time.Time
	_ = h.pool.QueryRow(ctx, `SELECT expiry_warning_sent_at FROM print_jobs WHERE id=$1`, job.ID).Scan(&warningSent)
	if warningSent == nil {
		t.Fatalf("expiry warning not recorded")
	}
	warnings := 0
	for _, c := range h.tg.take() {
		if c["method"] == "sendMessage" {
			if txt, _ := c["params"].(map[string]any)["text"].(string); strings.Contains(txt, "будет удалено") {
				warnings++
			}
		}
	}
	if warnings != 1 {
		t.Fatalf("expected exactly one expiry warning message, got %d", warnings)
	}
	// Second run within warning window must not duplicate the warning.
	h.jobsSvc.RunRetentionOnce(ctx)
	h.drainOutbox()
	for _, c := range h.tg.take() {
		if c["method"] == "sendMessage" {
			if txt, _ := c["params"].(map[string]any)["text"].(string); strings.Contains(txt, "будет удалено") {
				t.Fatalf("duplicate expiry warning sent")
			}
		}
	}

	// Advance past expiry: job expires, files are deleted, device event and
	// user notification are produced.
	clock = base.Add(13 * time.Hour)
	h.jobsSvc.RunRetentionOnce(ctx)
	var status string
	var deletedAt *time.Time
	var srcKey, storedPDFKey *string
	_ = h.pool.QueryRow(ctx, `SELECT status, deleted_at, source_storage_key, pdf_storage_key FROM print_jobs WHERE id=$1`, job.ID).Scan(&status, &deletedAt, &srcKey, &storedPDFKey)
	if status != string(contracts.JobExpired) || deletedAt == nil || srcKey != nil || storedPDFKey != nil {
		t.Fatalf("job not expired correctly: status=%s deleted=%v keys=%v/%v", status, deletedAt, srcKey, storedPDFKey)
	}
	if _, err := h.store.ReadAll(*pdfKey); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("expired job file must be deleted, got %v", err)
	}
	var cleanupPending int
	_ = h.pool.QueryRow(ctx, `SELECT count(*) FROM file_cleanup WHERE deleted_at IS NULL`).Scan(&cleanupPending)
	if cleanupPending != 0 {
		t.Fatalf("file_cleanup still has pending rows: %d", cleanupPending)
	}
	var devEvt string
	if err := h.pool.QueryRow(ctx, `SELECT event_type FROM device_outbox_events WHERE pc_id=$1 AND job_id=$2 ORDER BY id DESC LIMIT 1`, dev.pcID, job.ID).Scan(&devEvt); err != nil || devEvt != contracts.EventJobExpired {
		t.Fatalf("device expiry event missing: evt=%q err=%v", devEvt, err)
	}
	var expiredKey, expiredText string
	if err := h.pool.QueryRow(ctx, `SELECT idempotency_key, payload->'params'->>'text' FROM telegram_outbox WHERE payload->>'job_id'=$1 AND status='pending' AND idempotency_key LIKE '%:expired'`, job.ID).Scan(&expiredKey, &expiredText); err != nil {
		t.Fatalf("expired notification not enqueued: %v", err)
	}
	if !strings.Contains(expiredText, "Срок хранения") {
		t.Fatalf("unexpected expired notification text: %q", expiredText)
	}
	// The service clock was advanced 13h, so make the enqueued row due for the
	// test outbox processor (which uses wall clock).
	if _, err := h.pool.Exec(ctx, `UPDATE telegram_outbox SET next_attempt_at=$2 WHERE idempotency_key=$1`, expiredKey, time.Now().UTC().Add(-time.Second)); err != nil {
		t.Fatal(err)
	}
	h.drainOutbox()
	gotExpiredMsg := false
	for _, c := range h.tg.take() {
		if c["method"] == "sendMessage" {
			if txt, _ := c["params"].(map[string]any)["text"].(string); strings.Contains(txt, "Срок хранения") {
				gotExpiredMsg = true
			}
		}
	}
	if !gotExpiredMsg {
		t.Fatalf("expired notification not delivered")
	}
	h.expectError(h.do("GET", "/api/v1/miniapp/jobs/"+job.ID+"/preview", nil, userHdr), 410, "JOB_EXPIRED")
	// Another active job survives history cleanup.
	active := h.createJob(100, "Активно.pdf", 1)
	// History retention: 90 days after deletion the expired job row is purged.
	h.jobsSvc.WithClock(func() time.Time { return base.Add(13*time.Hour + 91*24*time.Hour) })
	h.jobsSvc.RunRetentionOnce(ctx)
	var gone int
	_ = h.pool.QueryRow(ctx, `SELECT count(*) FROM print_jobs WHERE id=$1`, job.ID).Scan(&gone)
	if gone != 0 {
		t.Fatalf("expired job should be purged after 90 days")
	}
	var activeStill int
	_ = h.pool.QueryRow(ctx, `SELECT count(*) FROM print_jobs WHERE id=$1`, active.ID).Scan(&activeStill)
	if activeStill != 1 {
		t.Fatalf("active job was deleted by history cleanup")
	}
}

func TestManualRetryAfterFailedAttempt(t *testing.T) {
	h := newHarness(t)
	dev := h.enrollDevice()
	caps := testCapabilities()
	printerID, capsHash := h.registerPrinter(dev, true, caps)
	userHdr := h.userHeaders(100)
	job := h.createJob(100, "Повтор.pdf", 2)
	received := h.receivedJob(dev, userHdr, job.ID, printerID, capsHash, caps, func(s *contracts.PrintSettings) { s.Copies = 2 })

	r := h.do("POST", "/api/v1/device/jobs/"+job.ID+"/claim", map[string]any{
		"expected_revision": received.Revision, "idempotency_key": "claim-retry-1",
	}, dev.header)
	if r.Status != 200 {
		t.Fatalf("claim: %d %s", r.Status, string(r.Body))
	}
	var claimed contracts.Job
	_ = json.Unmarshal(r.Body, &claimed)
	if claimed.Revision != 5 || claimed.SettingsOwner != contracts.OwnerPC {
		t.Fatalf("unexpected claimed job: %+v", claimed)
	}

	type attemptResp struct {
		Attempt contracts.PrintAttempt `json:"attempt"`
		Job     contracts.Job          `json:"job"`
	}
	r = h.do("POST", "/api/v1/device/jobs/"+job.ID+"/attempts", map[string]any{
		"idempotency_key": "attempt-key-A", "printer_id": printerID,
	}, dev.header)
	if r.Status != 201 {
		t.Fatalf("attempt A: %d %s", r.Status, string(r.Body))
	}
	var a1 attemptResp
	_ = json.Unmarshal(r.Body, &a1)
	if a1.Attempt.AttemptNo != 1 || a1.Job.Status != contracts.JobPrinting || a1.Job.Revision != 6 {
		t.Fatalf("unexpected attempt A: %+v / %+v", a1.Attempt, a1.Job)
	}
	// Failed attempt must not auto-retry.
	r = h.do("PATCH", "/api/v1/device/jobs/"+job.ID+"/attempts/"+a1.Attempt.ID, map[string]any{
		"status": "failed", "error_code": "SPOOLER_FAILED", "error_message": "Бумага закончилась", "finished_at": time.Now().UTC(),
	}, dev.header)
	if r.Status != 200 {
		t.Fatalf("patch failed: %d %s", r.Status, string(r.Body))
	}
	var failed attemptResp
	_ = json.Unmarshal(r.Body, &failed)
	if failed.Attempt.Status != contracts.AttemptFailed || failed.Job.Status != contracts.JobFailed || failed.Job.Revision != 7 {
		t.Fatalf("unexpected failed state: attempt=%s job=%s rev=%d", failed.Attempt.Status, failed.Job.Status, failed.Job.Revision)
	}
	var count int
	_ = h.pool.QueryRow(context.Background(), `SELECT count(*) FROM print_attempts WHERE job_id=$1`, job.ID).Scan(&count)
	if count != 1 {
		t.Fatalf("server must not auto-retry failed attempt, attempts=%d", count)
	}
	// Repeating the terminal PATCH is idempotent.
	r = h.do("PATCH", "/api/v1/device/jobs/"+job.ID+"/attempts/"+a1.Attempt.ID, map[string]any{"status": "failed"}, dev.header)
	if r.Status != 200 {
		t.Fatalf("repeat failed patch: %d %s", r.Status, string(r.Body))
	}
	_ = h.pool.QueryRow(context.Background(), `SELECT count(*) FROM print_attempts WHERE job_id=$1`, job.ID).Scan(&count)
	if count != 1 {
		t.Fatalf("repeat failed patch changed attempts: %d", count)
	}

	// Manual retry creates a second immutable attempt snapshot with a new key.
	r = h.do("POST", "/api/v1/device/jobs/"+job.ID+"/attempts", map[string]any{
		"idempotency_key": "attempt-key-B", "printer_id": printerID,
	}, dev.header)
	if r.Status != 201 {
		t.Fatalf("manual retry attempt B: %d %s", r.Status, string(r.Body))
	}
	var a2 attemptResp
	_ = json.Unmarshal(r.Body, &a2)
	if a2.Attempt.ID == a1.Attempt.ID || a2.Attempt.AttemptNo != 2 || a2.Attempt.Status != contracts.AttemptStarting {
		t.Fatalf("unexpected attempt B: %+v", a2.Attempt)
	}
	if a2.Job.Status != contracts.JobPrinting || a2.Job.Revision != 8 {
		t.Fatalf("unexpected job after manual retry: status=%s rev=%d", a2.Job.Status, a2.Job.Revision)
	}
	if a2.Attempt.SettingsSnapshot.Copies != 2 || a1.Attempt.SettingsSnapshot.Copies != 2 {
		t.Fatalf("immutable snapshots mismatch: first=%+v second=%+v", a1.Attempt.SettingsSnapshot, a2.Attempt.SettingsSnapshot)
	}
	// Replay of key B returns the same second attempt, no third attempt.
	r = h.do("POST", "/api/v1/device/jobs/"+job.ID+"/attempts", map[string]any{
		"idempotency_key": "attempt-key-B", "printer_id": printerID,
	}, dev.header)
	if r.Status != 201 {
		t.Fatalf("attempt B replay: %d %s", r.Status, string(r.Body))
	}
	var a2replay attemptResp
	_ = json.Unmarshal(r.Body, &a2replay)
	if a2replay.Attempt.ID != a2.Attempt.ID {
		t.Fatalf("attempt B replay created a different attempt")
	}
	_ = h.pool.QueryRow(context.Background(), `SELECT count(*) FROM print_attempts WHERE job_id=$1`, job.ID).Scan(&count)
	if count != 2 {
		t.Fatalf("expected exactly 2 attempts after manual retry, got %d", count)
	}
}
