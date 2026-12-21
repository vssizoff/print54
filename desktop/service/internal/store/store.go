// Package store is the durable local SQLite state of the print service:
// jobs, attempts, printer settings, the offline outbox and sync metadata.
package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	_ "modernc.org/sqlite"

	"printsystem/contracts"
)

type Store struct {
	db *sql.DB
}

// LocalJob is everything the PC knows about one assigned print job.
type LocalJob struct {
	Job           contracts.Job            `json:"job"`
	LocalSettings *contracts.PrintSettings `json:"local_settings,omitempty"`
	Revision      int64                    `json:"revision"`
	SettingsOwner contracts.SettingsOwner  `json:"settings_owner"`
	Status        contracts.JobStatus      `json:"status"`
	PrinterID     *string                  `json:"printer_id,omitempty"`
	SyncConflict  bool                     `json:"sync_conflict"`
	Conflict      *ConflictInfo            `json:"conflict,omitempty"`
	Downloaded    bool                     `json:"downloaded"`
	ReceivedAcked bool                     `json:"received_acked"`
	LocalDeleted  bool                     `json:"local_deleted"`
	PDFPath       string                   `json:"pdf_path,omitempty"`
	PDFSHA256     string                   `json:"pdf_sha256,omitempty"`
	ExpiresAt     time.Time                `json:"expires_at"`
	CreatedAt     time.Time                `json:"created_at"`
	UpdatedAt     time.Time                `json:"updated_at"`
	ReceivedAt    *time.Time               `json:"received_at,omitempty"`
	AttemptCount  int                      `json:"attempt_count"`
	ActiveAttempt string                   `json:"active_attempt,omitempty"`
	Dirty         bool                     `json:"dirty,omitempty"`
	// LastError is a safe local operation error shown in the UI.
	LastError string `json:"last_error,omitempty"`
}

type ConflictInfo struct {
	Code            string                   `json:"code"`
	Message         string                   `json:"message"`
	BaseRevision    int64                    `json:"base_revision"`
	ServerRevision  int64                    `json:"server_revision"`
	ServerSettings  *contracts.PrintSettings `json:"server_settings,omitempty"`
	LocalSettings   *contracts.PrintSettings `json:"local_settings,omitempty"`
	ServerPrinterID *string                  `json:"server_printer_id,omitempty"`
	LocalPrinterID  *string                  `json:"local_printer_id,omitempty"`
	ServerOwner     contracts.SettingsOwner  `json:"server_owner,omitempty"`
	DetectedAt      time.Time                `json:"detected_at"`
}

type LocalPrinter struct {
	OSPrinterKey   string                        `json:"os_printer_key"`
	SystemName     string                        `json:"system_name"`
	ServerID       string                        `json:"server_id,omitempty"`
	DisplayName    string                        `json:"display_name"`
	DefaultName    string                        `json:"default_name,omitempty"`
	Published      bool                          `json:"published"`
	Installed      bool                          `json:"installed"`
	State          contracts.PrinterState        `json:"state"`
	Capabilities   contracts.PrinterCapabilities `json:"capabilities"`
	CapabilityHash string                        `json:"capability_hash"`
	LastSeenAt     time.Time                     `json:"last_seen_at"`
	LastError      string                        `json:"last_error,omitempty"`
	NeedsSync      bool                          `json:"needs_sync,omitempty"`
}

type LocalAttempt struct {
	ID                string                       `json:"id"`
	JobID             string                       `json:"job_id"`
	AttemptNo         int                          `json:"attempt_no"`
	PrinterID         string                       `json:"printer_id"`
	PrinterSystemName string                       `json:"printer_system_name,omitempty"`
	SettingsSnapshot  contracts.PrintSettings      `json:"settings_snapshot"`
	Status            contracts.PrintAttemptStatus `json:"status"`
	OSJobID           string                       `json:"os_job_id,omitempty"`
	StartedAt         time.Time                    `json:"started_at"`
	SubmittedAt       *time.Time                   `json:"submitted_at,omitempty"`
	FinishedAt        *time.Time                   `json:"finished_at,omitempty"`
	ErrorCode         string                       `json:"error_code,omitempty"`
	ErrorMessage      string                       `json:"error_message,omitempty"`
	RawStatus         map[string]any               `json:"raw_status,omitempty"`
	IdempotencyKey    string                       `json:"idempotency_key"`
	ServerAttemptID   string                       `json:"server_attempt_id,omitempty"`
	Synced            bool                         `json:"synced,omitempty"`
	Offline           bool                         `json:"offline,omitempty"`
	LastPolledAt      *time.Time                   `json:"last_polled_at,omitempty"`
}

type OutboxEvent struct {
	EventID        string         `json:"event_id"`
	IdempotencyKey string         `json:"idempotency_key"`
	JobID          string         `json:"job_id"`
	EventType      string         `json:"event_type"`
	OccurredAt     time.Time      `json:"occurred_at"`
	Revision       int64          `json:"revision"`
	BaseRevision   int64          `json:"base_revision,omitempty"`
	Payload        map[string]any `json:"payload,omitempty"`
	Status         string         `json:"status"` // pending | conflict | error | done
	Attempts       int            `json:"attempts"`
	LastError      string         `json:"last_error,omitempty"`
	Result         map[string]any `json:"result,omitempty"`
	CreatedAt      time.Time      `json:"created_at"`
	// LocalAttemptID links attempt_status events to the local attempt row.
	LocalAttemptID string `json:"local_attempt_id,omitempty"`
}

func Open(path string) (*Store, error) {
	if path == "" {
		return nil, errors.New("путь к локальной БД не задан")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	dsn := fmt.Sprintf("file:%s?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)&_pragma=synchronous(FULL)", path)
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	s := &Store{db: db}
	if err := s.migrate(); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) Close() error { return s.db.Close() }

func (s *Store) migrate() error {
	schema := `
CREATE TABLE IF NOT EXISTS meta (
  key TEXT PRIMARY KEY,
  value TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS jobs (
  id TEXT PRIMARY KEY,
  state_json TEXT NOT NULL,
  updated_at TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS printers (
  os_printer_key TEXT PRIMARY KEY,
  data_json TEXT NOT NULL,
  updated_at TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS attempts (
  id TEXT PRIMARY KEY,
  job_id TEXT NOT NULL,
  data_json TEXT NOT NULL,
  updated_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_attempts_job ON attempts(job_id);
CREATE TABLE IF NOT EXISTS outbox (
  seq INTEGER PRIMARY KEY AUTOINCREMENT,
  event_id TEXT NOT NULL UNIQUE,
  job_id TEXT NOT NULL,
  status TEXT NOT NULL DEFAULT 'pending',
  data_json TEXT NOT NULL,
  updated_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_outbox_status ON outbox(status, seq);
CREATE TABLE IF NOT EXISTS event_log (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  kind TEXT NOT NULL,
  job_id TEXT,
  created_at TEXT NOT NULL
);
`
	_, err := s.db.Exec(schema)
	return err
}

func nowStr(t time.Time) string { return t.UTC().Format(time.RFC3339Nano) }

func (s *Store) GetMeta(key string) (string, bool, error) {
	var v string
	err := s.db.QueryRow(`SELECT value FROM meta WHERE key=?`, key).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return v, true, nil
}

func (s *Store) SetMeta(key, value string) error {
	_, err := s.db.Exec(`INSERT INTO meta(key,value) VALUES(?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, key, value)
	return err
}

func (s *Store) SaveJob(j LocalJob) error {
	j.UpdatedAt = time.Now().UTC()
	b, err := json.Marshal(j)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(`INSERT INTO jobs(id,state_json,updated_at) VALUES(?,?,?)
		ON CONFLICT(id) DO UPDATE SET state_json=excluded.state_json, updated_at=excluded.updated_at`,
		j.Job.ID, string(b), nowStr(j.UpdatedAt))
	return err
}

func (s *Store) GetJob(id string) (LocalJob, bool, error) {
	var raw string
	err := s.db.QueryRow(`SELECT state_json FROM jobs WHERE id=?`, id).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return LocalJob{}, false, nil
	}
	if err != nil {
		return LocalJob{}, false, err
	}
	var j LocalJob
	if err := json.Unmarshal([]byte(raw), &j); err != nil {
		return LocalJob{}, false, err
	}
	return j, true, nil
}

func (s *Store) ListJobs() ([]LocalJob, error) {
	rows, err := s.db.Query(`SELECT state_json FROM jobs ORDER BY updated_at DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []LocalJob
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		var j LocalJob
		if err := json.Unmarshal([]byte(raw), &j); err != nil {
			return nil, err
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

func (s *Store) DeleteJob(id string) error {
	_, err := s.db.Exec(`DELETE FROM jobs WHERE id=?`, id)
	return err
}

func (s *Store) SavePrinter(p LocalPrinter) error {
	b, err := json.Marshal(p)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(`INSERT INTO printers(os_printer_key,data_json,updated_at) VALUES(?,?,?)
		ON CONFLICT(os_printer_key) DO UPDATE SET data_json=excluded.data_json, updated_at=excluded.updated_at`,
		p.OSPrinterKey, string(b), nowStr(time.Now()))
	return err
}

func (s *Store) GetPrinter(key string) (LocalPrinter, bool, error) {
	var raw string
	err := s.db.QueryRow(`SELECT data_json FROM printers WHERE os_printer_key=?`, key).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return LocalPrinter{}, false, nil
	}
	if err != nil {
		return LocalPrinter{}, false, err
	}
	var p LocalPrinter
	if err := json.Unmarshal([]byte(raw), &p); err != nil {
		return LocalPrinter{}, false, err
	}
	return p, true, nil
}

func (s *Store) ListPrinters() ([]LocalPrinter, error) {
	rows, err := s.db.Query(`SELECT data_json FROM printers ORDER BY os_printer_key`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []LocalPrinter
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		var p LocalPrinter
		if err := json.Unmarshal([]byte(raw), &p); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func (s *Store) SaveAttempt(a LocalAttempt) error {
	b, err := json.Marshal(a)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(`INSERT INTO attempts(id,job_id,data_json,updated_at) VALUES(?,?,?,?)
		ON CONFLICT(id) DO UPDATE SET data_json=excluded.data_json, updated_at=excluded.updated_at`,
		a.ID, a.JobID, string(b), nowStr(time.Now()))
	return err
}

func (s *Store) GetAttempt(id string) (LocalAttempt, bool, error) {
	var raw string
	err := s.db.QueryRow(`SELECT data_json FROM attempts WHERE id=?`, id).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return LocalAttempt{}, false, nil
	}
	if err != nil {
		return LocalAttempt{}, false, err
	}
	var a LocalAttempt
	if err := json.Unmarshal([]byte(raw), &a); err != nil {
		return LocalAttempt{}, false, err
	}
	return a, true, nil
}

func (s *Store) FindAttemptByOSJob(systemName, osJobID string) (LocalAttempt, bool, error) {
	rows, err := s.db.Query(`SELECT data_json FROM attempts`)
	if err != nil {
		return LocalAttempt{}, false, err
	}
	defer rows.Close()
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return LocalAttempt{}, false, err
		}
		var a LocalAttempt
		if json.Unmarshal([]byte(raw), &a) == nil && a.OSJobID == osJobID && (systemName == "" || a.PrinterSystemName == systemName) {
			return a, true, nil
		}
	}
	return LocalAttempt{}, false, rows.Err()
}

func (s *Store) ListAttemptsByJob(jobID string) ([]LocalAttempt, error) {
	rows, err := s.db.Query(`SELECT data_json FROM attempts WHERE job_id=? ORDER BY json_extract(data_json,'$.attempt_no')`, jobID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []LocalAttempt
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		var a LocalAttempt
		if err := json.Unmarshal([]byte(raw), &a); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

func (s *Store) ListActiveAttempts() ([]LocalAttempt, error) {
	rows, err := s.db.Query(`SELECT data_json FROM attempts WHERE json_extract(data_json,'$.status') IN ('starting','submitted','processing')`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []LocalAttempt
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		var a LocalAttempt
		if err := json.Unmarshal([]byte(raw), &a); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// EnqueueEvent inserts an outbox event unless an event with the same
// event_id already exists.
func (s *Store) EnqueueEvent(ev OutboxEvent) error {
	if ev.EventID == "" {
		return errors.New("пустой event_id")
	}
	if ev.Status == "" {
		ev.Status = "pending"
	}
	if ev.CreatedAt.IsZero() {
		ev.CreatedAt = time.Now().UTC()
	}
	b, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(`INSERT INTO outbox(event_id,job_id,status,data_json,updated_at) VALUES(?,?,?,?,?)
		ON CONFLICT(event_id) DO NOTHING`, ev.EventID, ev.JobID, ev.Status, string(b), nowStr(time.Now()))
	return err
}

func (s *Store) ListPendingEvents(limit int) ([]OutboxEvent, error) {
	if limit <= 0 {
		limit = 100
	}
	rows, err := s.db.Query(`SELECT data_json FROM outbox WHERE status='pending' ORDER BY seq LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []OutboxEvent
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		var ev OutboxEvent
		if err := json.Unmarshal([]byte(raw), &ev); err != nil {
			return nil, err
		}
		out = append(out, ev)
	}
	return out, rows.Err()
}

func (s *Store) HasPendingEventsForJob(jobID string) (bool, error) {
	var n int
	err := s.db.QueryRow(`SELECT count(*) FROM outbox WHERE job_id=? AND status='pending'`, jobID).Scan(&n)
	return n > 0, err
}

func (s *Store) MarkPendingJobEvents(jobID, status, reason string) error {
	rows, err := s.db.Query(`SELECT data_json FROM outbox WHERE job_id=? AND status='pending'`, jobID)
	if err != nil {
		return err
	}
	var evs []OutboxEvent
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			rows.Close()
			return err
		}
		var ev OutboxEvent
		if err := json.Unmarshal([]byte(raw), &ev); err == nil {
			evs = append(evs, ev)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, ev := range evs {
		ev.Status = status
		if reason != "" {
			ev.LastError = reason
		}
		if err := s.UpdateEvent(ev); err != nil {
			return err
		}
	}
	return nil
}

// ResolveJobEvents closes all non-final outbox events for a job after the
// operator reconciled a conflict.
func (s *Store) ResolveJobEvents(jobID string) error {
	rows, err := s.db.Query(`SELECT data_json FROM outbox WHERE job_id=? AND status IN ('pending','conflict','error') AND json_extract(data_json,'$.event_type') <> 'received'`, jobID)
	if err != nil {
		return err
	}
	var evs []OutboxEvent
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			rows.Close()
			return err
		}
		var ev OutboxEvent
		if json.Unmarshal([]byte(raw), &ev) == nil {
			evs = append(evs, ev)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, ev := range evs {
		ev.Status = "done"
		ev.LastError = "сверено оператором"
		if err := s.UpdateEvent(ev); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) HasPendingEventForJob(jobID, eventType string) (bool, error) {
	var n int
	err := s.db.QueryRow(`SELECT count(*) FROM outbox WHERE job_id=? AND status='pending' AND json_extract(data_json,'$.event_type')=?`, jobID, eventType).Scan(&n)
	return n > 0, err
}

func (s *Store) UpdateEvent(ev OutboxEvent) error {
	b, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(`UPDATE outbox SET status=?, data_json=?, updated_at=? WHERE event_id=?`,
		ev.Status, string(b), nowStr(time.Now()), ev.EventID)
	return err
}

func (s *Store) ListAllEvents(limit int) ([]OutboxEvent, error) {
	if limit <= 0 {
		limit = 200
	}
	rows, err := s.db.Query(`SELECT data_json FROM outbox ORDER BY seq DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []OutboxEvent
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		var ev OutboxEvent
		if err := json.Unmarshal([]byte(raw), &ev); err != nil {
			return nil, err
		}
		out = append(out, ev)
	}
	return out, rows.Err()
}

func (s *Store) CountPendingEvents() (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT count(*) FROM outbox WHERE status IN ('pending','conflict','error')`).Scan(&n)
	return n, err
}

func (s *Store) RequeueEvent(eventID string) error {
	rows, err := s.db.Query(`SELECT data_json FROM outbox WHERE event_id=?`, eventID)
	if err != nil {
		return err
	}
	defer rows.Close()
	if !rows.Next() {
		return errors.New("событие не найдено")
	}
	var raw string
	if err := rows.Scan(&raw); err != nil {
		return err
	}
	var ev OutboxEvent
	if err := json.Unmarshal([]byte(raw), &ev); err != nil {
		return err
	}
	ev.Status = "pending"
	ev.Attempts = 0
	ev.LastError = ""
	return s.UpdateEvent(ev)
}

func (s *Store) AppendLog(kind, jobID string) error {
	_, err := s.db.Exec(`INSERT INTO event_log(kind,job_id,created_at) VALUES(?,?,?)`, kind, jobID, nowStr(time.Now()))
	return err
}

func (s *Store) LastLogID() (int64, error) {
	var id int64
	err := s.db.QueryRow(`SELECT COALESCE(MAX(id),0) FROM event_log`).Scan(&id)
	return id, err
}

func (s *Store) EventsAfter(lastID int64) ([]string, error) {
	rows, err := s.db.Query(`SELECT kind FROM event_log WHERE id>? ORDER BY id LIMIT 100`, lastID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			return nil, err
		}
		out = append(out, k)
	}
	return out, rows.Err()
}
