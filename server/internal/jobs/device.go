package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"printsystem/contracts"
	"printsystem/server/internal/apperr"
	"printsystem/server/internal/db"
	"printsystem/server/internal/storage"
)

// SyncResponse is returned by GET /device/sync.
type SyncResponse struct {
	ServerTime time.Time               `json:"server_time"`
	Cursor     int64                   `json:"cursor"`
	Events     []contracts.DeviceEvent `json:"events"`
	Jobs       []contracts.Job         `json:"jobs"`
}

// Sync returns durable events after cursor plus all non-terminal jobs assigned
// to this PC so that a long offline period can be recovered.
func (s *Service) Sync(ctx context.Context, pcID string, cursor int64) (SyncResponse, error) {
	if cursor < 0 {
		cursor = 0
	}
	var maxID int64
	if err := s.pool.QueryRow(ctx, `SELECT COALESCE(MAX(id),0) FROM device_outbox_events WHERE pc_id=$1`, pcID).Scan(&maxID); err != nil {
		return SyncResponse{}, err
	}
	events, err := s.devices.ListEvents(ctx, pcID, cursor, 500)
	if err != nil {
		return SyncResponse{}, err
	}
	// Never return events beyond the cursor snapshot.
	filtered := make([]contracts.DeviceEvent, 0, len(events))
	for _, e := range events {
		if e.ID <= maxID {
			filtered = append(filtered, e)
		}
	}
	rows, err := s.pool.Query(ctx, `SELECT `+jobCols+` FROM print_jobs j
		WHERE j.pc_id=$1 AND j.status NOT IN ('completed','cancelled','deleted_on_pc','expired')
		ORDER BY j.created_at`, pcID)
	if err != nil {
		return SyncResponse{}, err
	}
	defer rows.Close()
	jobs := []contracts.Job{}
	for rows.Next() {
		j, err := scanJob(rows)
		if err != nil {
			return SyncResponse{}, err
		}
		jobs = append(jobs, j)
	}
	if err := rows.Err(); err != nil {
		return SyncResponse{}, err
	}
	return SyncResponse{ServerTime: s.now().UTC(), Cursor: maxID, Events: filtered, Jobs: jobs}, nil
}

// GetDeviceJob returns job metadata only if the job is assigned to pcID.
func (s *Service) GetDeviceJob(ctx context.Context, pcID, jobID string) (contracts.Job, error) {
	j, err := s.getJobTx(ctx, s.pool, jobID, false)
	if err != nil {
		return j, err
	}
	if j.PCID == nil || *j.PCID != pcID {
		return contracts.Job{}, apperr.New(apperr.CodeNotFound, "задание не найдено", nil)
	}
	return j, nil
}

// GetContent returns the normalized PDF for a job assigned to pcID.
func (s *Service) GetContent(ctx context.Context, pcID, jobID string) ([]byte, contracts.Job, error) {
	j, err := s.GetDeviceJob(ctx, pcID, jobID)
	if err != nil {
		return nil, j, err
	}
	if j.PDFStorageKey == nil || j.Status == contracts.JobExpired || j.Status == contracts.JobCompleted || j.Status == contracts.JobDeletedOnPC || j.Status == contracts.JobCancelled {
		return nil, j, apperr.New(apperr.CodeJobExpired, "Файл задания уже удалён", nil)
	}
	data, err := s.store.ReadAll(*j.PDFStorageKey)
	if errors.Is(err, storage.ErrNotFound) {
		return nil, j, apperr.New(apperr.CodeJobExpired, "Файл задания отсутствует", nil)
	}
	if err != nil {
		return nil, j, err
	}
	return data, j, nil
}

type ReceivedInput struct {
	IdempotencyKey string `json:"idempotency_key"`
	Revision       int64  `json:"revision"`
	PDFSHA256      string `json:"pdf_sha256"`
	LocalStorageOK bool   `json:"local_storage_confirmed"`
}

// MarkReceived handles POST /device/jobs/{id}/received idempotently.
func (s *Service) MarkReceived(ctx context.Context, pcID, jobID string, in ReceivedInput) (contracts.Job, error) {
	now := s.now().UTC()
	if !in.LocalStorageOK {
		return contracts.Job{}, apperr.New(apperr.CodeValidation, "local_storage_confirmed должен быть true", nil)
	}
	if strings.TrimSpace(in.PDFSHA256) == "" {
		return contracts.Job{}, apperr.New(apperr.CodeValidation, "pdf_sha256 обязателен", nil)
	}
	var job contracts.Job
	err := db.RunInTx(ctx, s.pool, func(tx pgx.Tx) error {
		j, err := s.getJobTx(ctx, tx, jobID, true)
		if err != nil {
			return err
		}
		if j.PCID == nil || *j.PCID != pcID {
			return apperr.New(apperr.CodeNotFound, "задание не найдено", nil)
		}
		if in.IdempotencyKey != "" {
			var storedKey *string
			if err := tx.QueryRow(ctx, `SELECT received_idempotency_key FROM print_jobs WHERE id=$1`, jobID).Scan(&storedKey); err != nil {
				return err
			}
			if storedKey != nil && *storedKey == in.IdempotencyKey {
				job = j
				return nil
			}
		}
		if in.PDFSHA256 != j.PDFSHA256 {
			return apperr.New(apperr.CodeValidation, "pdf_sha256 не совпадает с заданием", nil)
		}
		if j.Status != contracts.JobQueued {
			if contracts.IsTerminalJobStatus(j.Status) {
				return apperr.New(apperr.CodeJobTerminal, "Задание уже завершено", nil)
			}
			if j.PCReceivedAt != nil {
				// Already received (retry without/with different key): idempotent.
				job = j
				return nil
			}
			return apperr.New(apperr.CodeJobTerminal, "Задание нельзя подтвердить в текущем статусе", nil)
		}
		if in.Revision != j.Revision {
			return apperr.WithStatus(apperr.CodeRevisionConflict, "Ревизия задания устарела", statusConflict, map[string]any{
				"current_revision": j.Revision, "job": j,
			})
		}
		if !now.Before(j.ExpiresAt) {
			return apperr.New(apperr.CodeJobExpired, "Срок хранения задания истёк", nil)
		}
		newRev := j.Revision + 1
		receiptKey := in.IdempotencyKey
		if receiptKey == "" {
			receiptKey = uuid.NewString()
		}
		_, err = tx.Exec(ctx, `UPDATE print_jobs SET status='received', pc_received_at=$2, received_idempotency_key=$3,
			revision=$4, updated_at=$2 WHERE id=$1`, jobID, now, receiptKey, newRev)
		if err != nil {
			return err
		}
		if err := s.insertEvent(ctx, tx, jobID, "received", "pc", pcID, string(j.Status), string(contracts.JobReceived), newRev, nil, now); err != nil {
			return err
		}
		// Opening the PC editor later claims ownership; receipt itself keeps telegram ownership.
		text := fmt.Sprintf("ПК получил задание «%s» (%d стр.). Оно ожидает оператора на ПК печати.", j.SourceFilename, j.PageCount)
		if err := s.notifyUser(ctx, tx, j, "received", text, nil, now); err != nil {
			return err
		}
		job, err = s.getJobTx(ctx, tx, jobID, false)
		return err
	})
	return job, err
}

type ClaimInput struct {
	ExpectedRevision int64            `json:"expected_revision"`
	IdempotencyKey   string           `json:"idempotency_key"`
	BaseRevision     int64            `json:"base_revision,omitempty"`
	LocalPrinterID   string           `json:"local_printer_id,omitempty"`
	LocalSettings    *json.RawMessage `json:"local_settings,omitempty"`
}

type claimResult struct {
	Status          string                   `json:"status"`
	Code            string                   `json:"code,omitempty"`
	Message         string                   `json:"message,omitempty"`
	BaseRevision    int64                    `json:"base_revision,omitempty"`
	ServerRevision  int64                    `json:"server_revision,omitempty"`
	ServerSettings  *contracts.PrintSettings `json:"server_settings,omitempty"`
	LocalSettings   json.RawMessage          `json:"local_settings,omitempty"`
	ServerPrinterID *string                  `json:"server_printer_id,omitempty"`
	LocalPrinterID  string                   `json:"local_printer_id,omitempty"`
	ServerOwner     contracts.SettingsOwner  `json:"server_owner,omitempty"`
}

// Claim atomically transfers settings ownership telegram -> pc. It records
// OFFLINE_REVISION_CONFLICT (without last-write-wins) when an offline claim
// carries a base_revision that no longer matches the server revision.
func (s *Service) Claim(ctx context.Context, pcID, jobID string, in ClaimInput) (contracts.Job, error) {
	now := s.now().UTC()
	var job contracts.Job
	var conflictErr error
	err := db.RunInTx(ctx, s.pool, func(tx pgx.Tx) error {
		j, err := s.getJobTx(ctx, tx, jobID, true)
		if err != nil {
			return err
		}
		if j.PCID == nil || *j.PCID != pcID {
			return apperr.New(apperr.CodeNotFound, "задание не найдено", nil)
		}
		if in.IdempotencyKey != "" {
			var storedKey *string
			var resRaw []byte
			if err := tx.QueryRow(ctx, `SELECT claim_idempotency_key, claim_result FROM print_jobs WHERE id=$1`, jobID).Scan(&storedKey, &resRaw); err != nil {
				return err
			}
			if storedKey != nil && *storedKey == in.IdempotencyKey {
				var res claimResult
				if len(resRaw) > 0 {
					_ = json.Unmarshal(resRaw, &res)
				}
				if res.Status == "conflict" {
					conflictErr = conflictFromResult(res, j)
					job = j
					return nil
				}
				job = j
				return nil
			}
		}
		if contracts.IsTerminalJobStatus(j.Status) || j.Status == contracts.JobPrinting {
			return apperr.New(apperr.CodeJobTerminal, "Задание уже завершено или печатается", nil)
		}
		if !now.Before(j.ExpiresAt) {
			return apperr.New(apperr.CodeJobExpired, "Срок хранения задания истёк", nil)
		}
		if j.SettingsOwner == contracts.OwnerPC {
			// Ownership is never returned to Telegram; repeated claim is a no-op.
			if in.IdempotencyKey != "" {
				resRaw, _ := json.Marshal(claimResult{Status: "ok"})
				_, _ = tx.Exec(ctx, `UPDATE print_jobs SET claim_idempotency_key=$2, claim_result=$3::jsonb WHERE id=$1`, jobID, in.IdempotencyKey, string(resRaw))
			}
			job = j
			return nil
		}
		// Offline claim decision: base_revision must match server revision.
		if in.BaseRevision > 0 && in.BaseRevision != j.Revision {
			res := claimResult{
				Status: "conflict", Code: apperr.CodeOfflineRevConflict,
				Message:      "Офлайн-изменения основаны на устаревшей ревизии. Требуется сверка на ПК.",
				BaseRevision: in.BaseRevision, ServerRevision: j.Revision,
				ServerPrinterID: j.PrinterID, LocalPrinterID: in.LocalPrinterID, ServerOwner: j.SettingsOwner,
			}
			serverSettings := j.Settings
			res.ServerSettings = &serverSettings
			if in.LocalSettings != nil {
				res.LocalSettings = *in.LocalSettings
			}
			resRaw, _ := json.Marshal(res)
			payload := map[string]any{
				"server_revision": j.Revision, "base_revision": in.BaseRevision,
				"server_settings": j.Settings, "server_printer_id": j.PrinterID,
				"server_owner": j.SettingsOwner,
			}
			if in.LocalPrinterID != "" {
				payload["local_printer_id"] = in.LocalPrinterID
			}
			if in.LocalSettings != nil {
				payload["local_settings"] = json.RawMessage(*in.LocalSettings)
			}
			if _, err := tx.Exec(ctx, `UPDATE print_jobs SET sync_conflict=TRUE, updated_at=$2,
				claim_idempotency_key=CASE WHEN $3 = '' THEN claim_idempotency_key ELSE $3 END,
				claim_result=CASE WHEN $3 = '' THEN claim_result ELSE $4::jsonb END
				WHERE id=$1`, jobID, now, in.IdempotencyKey, string(resRaw)); err != nil {
				return err
			}
			if err := s.insertEvent(ctx, tx, jobID, "offline_revision_conflict", "pc", pcID, string(j.Status), string(j.Status), j.Revision, payload, now); err != nil {
				return err
			}
			conflictErr = conflictFromResult(res, j)
			job = j
			return nil
		}
		if in.ExpectedRevision != 0 && in.ExpectedRevision != j.Revision {
			return apperr.WithStatus(apperr.CodeRevisionConflict, "Задание было изменено. Обновите задание и повторите действие.", statusConflict, map[string]any{
				"current_revision": j.Revision, "job": j,
			})
		}
		if j.PCReceivedAt == nil {
			return apperr.New(apperr.CodeValidation, "ПК ещё не подтвердил получение задания", nil)
		}
		newRev := j.Revision + 1
		resRaw, _ := json.Marshal(claimResult{Status: "ok", ServerRevision: newRev})
		_, err = tx.Exec(ctx, `UPDATE print_jobs SET settings_owner='pc', pc_claimed_at=$2, revision=$3, updated_at=$2,
			sync_conflict=FALSE, claim_idempotency_key=CASE WHEN $4 = '' THEN claim_idempotency_key ELSE $4 END,
			claim_result=CASE WHEN $4 = '' THEN claim_result ELSE $5::jsonb END WHERE id=$1`,
			jobID, now, newRev, in.IdempotencyKey, string(resRaw))
		if err != nil {
			return err
		}
		if err := s.insertEvent(ctx, tx, jobID, "settings_owner_changed", "pc", pcID, string(j.Status), string(j.Status), newRev, map[string]any{
			"from": "telegram", "to": "pc",
		}, now); err != nil {
			return err
		}
		// Telegram user sees that control moved to the PC; button is removed.
		if j.TelegramChatID != nil && j.TelegramMessageID != nil {
			text := fmt.Sprintf("Задание «%s»: настройки переданы на ПК печати. Управление доступно только на ПК.", j.SourceFilename)
			if err := s.updateMessage(ctx, tx, j, "owner_pc", text, nil, now); err != nil {
				return err
			}
		}
		job, err = s.getJobTx(ctx, tx, jobID, false)
		return err
	})
	if err != nil {
		return contracts.Job{}, err
	}
	if conflictErr != nil {
		return job, conflictErr
	}
	return job, nil
}

func conflictFromResult(res claimResult, j contracts.Job) error {
	details := map[string]any{
		"server_revision": res.ServerRevision, "base_revision": res.BaseRevision,
		"server_settings": res.ServerSettings, "server_printer_id": res.ServerPrinterID,
		"server_owner": res.ServerOwner, "job": j,
	}
	if res.LocalPrinterID != "" {
		details["local_printer_id"] = res.LocalPrinterID
	}
	if len(res.LocalSettings) > 0 {
		details["local_settings"] = json.RawMessage(res.LocalSettings)
	}
	return apperr.WithStatus(apperr.CodeOfflineRevConflict, res.Message, statusConflict, details)
}

// UpdateSettingsForDevice handles PUT /device/jobs/{id}/settings.
func (s *Service) UpdateSettingsForDevice(ctx context.Context, pcID, jobID string, in SettingsInput) (contracts.Job, error) {
	now := s.now().UTC()
	var job contracts.Job
	err := db.RunInTx(ctx, s.pool, func(tx pgx.Tx) error {
		j, err := s.updateSettingsDeviceTx(ctx, tx, pcID, jobID, in, now)
		job = j
		return err
	})
	return job, err
}

func (s *Service) updateSettingsDeviceTx(ctx context.Context, tx pgx.Tx, pcID, jobID string, in SettingsInput, now time.Time) (contracts.Job, error) {
	j, err := s.getJobTx(ctx, tx, jobID, true)
	if err != nil {
		return contracts.Job{}, err
	}
	if j.PCID == nil || *j.PCID != pcID {
		return contracts.Job{}, apperr.New(apperr.CodeNotFound, "задание не найдено", nil)
	}
	if j.SettingsOwner != contracts.OwnerPC {
		return contracts.Job{}, apperr.New(apperr.CodeControlTransferred, "Сначала откройте задание на ПК (настройки ещё принадлежат Telegram)", nil)
	}
	if contracts.IsTerminalJobStatus(j.Status) || j.Status == contracts.JobPrinting || j.Status == contracts.JobQueued || j.Status == contracts.JobAwaitingConfiguration {
		return contracts.Job{}, apperr.New(apperr.CodeJobTerminal, "Задание нельзя редактировать в текущем статусе", nil)
	}
	if !now.Before(j.ExpiresAt) {
		return contracts.Job{}, apperr.New(apperr.CodeJobExpired, "Срок хранения задания истёк", nil)
	}
	if in.ExpectedRevision != j.Revision {
		return contracts.Job{}, apperr.WithStatus(apperr.CodeRevisionConflict, "Задание было изменено. Обновите данные.", statusConflict, map[string]any{
			"current_revision": j.Revision, "job": j,
		})
	}
	p, settings, err := s.validatePrinterSettings(ctx, tx, &j, in)
	if err != nil {
		return contracts.Job{}, err
	}
	if p.PCID != pcID {
		return contracts.Job{}, apperr.New(apperr.CodeValidation, "Принтер принадлежит другому ПК", nil)
	}
	newRev := j.Revision + 1
	settingsRaw, _ := json.Marshal(settings)
	_, err = tx.Exec(ctx, `UPDATE print_jobs SET printer_id=$2, settings=$3::jsonb, capabilities_hash=$4,
		revision=$5, updated_at=$6, sync_conflict=FALSE WHERE id=$1`,
		jobID, p.ID, string(settingsRaw), p.CapabilitiesHash, newRev, now)
	if err != nil {
		return contracts.Job{}, err
	}
	if err := s.insertEvent(ctx, tx, jobID, "settings_updated", "pc", pcID, string(j.Status), string(j.Status), newRev, map[string]any{
		"printer_id": p.ID, "capabilities_hash": p.CapabilitiesHash, "settings": settings,
	}, now); err != nil {
		return contracts.Job{}, err
	}
	return s.getJobTx(ctx, tx, jobID, false)
}

// CreateAttempt handles POST /device/jobs/{id}/attempts. Idempotent by key;
// never retries automatically (each call with a new key is an operator action).
func (s *Service) CreateAttempt(ctx context.Context, pcID, jobID, idempotencyKey string) (contracts.PrintAttempt, contracts.Job, error) {
	now := s.now().UTC()
	if idempotencyKey == "" {
		return contracts.PrintAttempt{}, contracts.Job{}, apperr.New(apperr.CodeValidation, "idempotency_key обязателен", nil)
	}
	var attempt contracts.PrintAttempt
	var job contracts.Job
	err := db.RunInTx(ctx, s.pool, func(tx pgx.Tx) error {
		if existing, j, err := s.findAttemptByKey(ctx, tx, jobID, idempotencyKey); err == nil {
			if j.PCID == nil || *j.PCID != pcID {
				return apperr.New(apperr.CodeNotFound, "задание не найдено", nil)
			}
			attempt, job = existing, j
			return nil
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		j, err := s.getJobTx(ctx, tx, jobID, true)
		if err != nil {
			return err
		}
		if j.PCID == nil || *j.PCID != pcID {
			return apperr.New(apperr.CodeNotFound, "задание не найдено", nil)
		}
		if !now.Before(j.ExpiresAt) {
			return apperr.New(apperr.CodeJobExpired, "Срок хранения задания истёк", nil)
		}
		if j.SyncConflict {
			return apperr.New(apperr.CodeSyncConflict, "Обнаружен конфликт офлайн-ревизий. Требуется сверка настроек на ПК.", nil)
		}
		if j.Status != contracts.JobReceived && j.Status != contracts.JobFailed {
			if j.Status == contracts.JobPrinting {
				return apperr.New(apperr.CodeAttemptActive, "Предыдущая попытка печати ещё выполняется", nil)
			}
			return apperr.New(apperr.CodeJobTerminal, "Печать невозможна в текущем статусе задания", nil)
		}
		var active int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM print_attempts WHERE job_id=$1 AND status IN ('starting','submitted','processing')`, jobID).Scan(&active); err != nil {
			return err
		}
		if active > 0 {
			return apperr.New(apperr.CodeAttemptActive, "Предыдущая попытка печати ещё выполняется", nil)
		}
		if j.PrinterID == nil {
			return apperr.New(apperr.CodePrinterUnavailable, "Принтер не выбран", nil)
		}
		p, settings, err := s.validatePrinterSettings(ctx, tx, &j, SettingsInput{
			PrinterID: *j.PrinterID, CapabilitiesHash: j.CapabilitiesHash, Settings: j.Settings,
		})
		if err != nil {
			return err
		}
		newRev := j.Revision + 1
		// Launching print also transfers ownership if still telegram-owned.
		owner := j.SettingsOwner
		claimed := j.PCClaimedAt
		if owner == contracts.OwnerTelegram {
			owner = contracts.OwnerPC
			claimed = &now
			if err := s.insertEvent(ctx, tx, jobID, "settings_owner_changed", "pc", pcID, string(j.Status), string(contracts.JobPrinting), newRev, map[string]any{
				"from": "telegram", "to": "pc", "reason": "print_started",
			}, now); err != nil {
				return err
			}
		}
		var nextNo int
		if err := tx.QueryRow(ctx, `SELECT COALESCE(MAX(attempt_no),0)+1 FROM print_attempts WHERE job_id=$1`, jobID).Scan(&nextNo); err != nil {
			return err
		}
		settingsRaw, _ := json.Marshal(settings)
		attemptID := uuid.NewString()
		_, err = tx.Exec(ctx, `INSERT INTO print_attempts(id, job_id, attempt_no, pc_id, printer_id, settings_snapshot, status, idempotency_key, started_at)
			VALUES ($1,$2,$3,$4,$5,$6::jsonb,'starting',$7,$8)`,
			attemptID, jobID, nextNo, pcID, p.ID, string(settingsRaw), idempotencyKey, now)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE print_jobs SET status='printing', settings_owner=$2, pc_claimed_at=$3, revision=$4,
			updated_at=$5, printer_id=$6, capabilities_hash=$7, sync_conflict=FALSE WHERE id=$1`,
			jobID, string(owner), claimed, newRev, now, p.ID, p.CapabilitiesHash)
		if err != nil {
			return err
		}
		if err := s.insertEvent(ctx, tx, jobID, "attempt_started", "pc", pcID, string(j.Status), string(contracts.JobPrinting), newRev, map[string]any{
			"attempt_id": attemptID, "attempt_no": nextNo, "printer_id": p.ID, "settings": settings,
		}, now); err != nil {
			return err
		}
		attempt = contracts.PrintAttempt{
			ID: attemptID, JobID: jobID, AttemptNo: nextNo, PCID: pcID, PrinterID: p.ID,
			SettingsSnapshot: settings, Status: contracts.AttemptStarting, StartedAt: now,
		}
		job, err = s.getJobTx(ctx, tx, jobID, false)
		return err
	})
	return attempt, job, err
}

func (s *Service) findAttemptByKey(ctx context.Context, q db.Q, jobID, key string) (contracts.PrintAttempt, contracts.Job, error) {
	var a contracts.PrintAttempt
	var settingsRaw []byte
	err := q.QueryRow(ctx, `SELECT id, job_id, attempt_no, pc_id, printer_id, settings_snapshot, status,
		os_job_id, started_at, submitted_at, finished_at, error_code, error_message, raw_status
		FROM print_attempts WHERE job_id=$1 AND idempotency_key=$2`, jobID, key).Scan(
		&a.ID, &a.JobID, &a.AttemptNo, &a.PCID, &a.PrinterID, &settingsRaw, &a.Status,
		&a.OSJobID, &a.StartedAt, &a.SubmittedAt, &a.FinishedAt, &a.ErrorCode, &a.ErrorMessage, &a.RawStatus)
	if err != nil {
		return a, contracts.Job{}, err
	}
	_ = json.Unmarshal(settingsRaw, &a.SettingsSnapshot)
	j, err := s.getJobTx(ctx, q, jobID, false)
	return a, j, err
}

type AttemptPatch struct {
	Status       *string        `json:"status"`
	OSJobID      *string        `json:"os_job_id"`
	SubmittedAt  *time.Time     `json:"submitted_at"`
	FinishedAt   *time.Time     `json:"finished_at"`
	ErrorCode    *string        `json:"error_code"`
	ErrorMessage *string        `json:"error_message"`
	RawStatus    map[string]any `json:"raw_status"`
}

// PatchAttempt handles PATCH /device/jobs/{id}/attempts/{attempt_id}.
func (s *Service) PatchAttempt(ctx context.Context, pcID, jobID, attemptID string, in AttemptPatch) (contracts.PrintAttempt, contracts.Job, error) {
	now := s.now().UTC()
	var attempt contracts.PrintAttempt
	var job contracts.Job
	var removeKeys []*string
	err := db.RunInTx(ctx, s.pool, func(tx pgx.Tx) error {
		j, err := s.getJobTx(ctx, tx, jobID, true)
		if err != nil {
			return err
		}
		if j.PCID == nil || *j.PCID != pcID {
			return apperr.New(apperr.CodeNotFound, "задание не найдено", nil)
		}
		var settingsRaw []byte
		var rawStatus []byte
		err = tx.QueryRow(ctx, `SELECT id, job_id, attempt_no, pc_id, printer_id, settings_snapshot, status,
			os_job_id, started_at, submitted_at, finished_at, error_code, error_message, raw_status
			FROM print_attempts WHERE id=$1 AND job_id=$2 FOR UPDATE`, attemptID, jobID).Scan(
			&attempt.ID, &attempt.JobID, &attempt.AttemptNo, &attempt.PCID, &attempt.PrinterID, &settingsRaw, &attempt.Status,
			&attempt.OSJobID, &attempt.StartedAt, &attempt.SubmittedAt, &attempt.FinishedAt, &attempt.ErrorCode, &attempt.ErrorMessage, &rawStatus)
		if errors.Is(err, pgx.ErrNoRows) {
			return apperr.New(apperr.CodeNotFound, "попытка печати не найдена", nil)
		}
		if err != nil {
			return err
		}
		_ = json.Unmarshal(settingsRaw, &attempt.SettingsSnapshot)
		if len(rawStatus) > 0 {
			_ = json.Unmarshal(rawStatus, &attempt.RawStatus)
		}
		target := attempt.Status
		if in.Status != nil && *in.Status != "" {
			target = contracts.PrintAttemptStatus(*in.Status)
			if !contracts.CanTransitionAttempt(attempt.Status, target) {
				if contracts.IsTerminalAttemptStatus(attempt.Status) {
					if attempt.Status == target {
						// Idempotent repeat of the final status.
						job = j
						return nil
					}
					return apperr.New(apperr.CodeJobTerminal, "Попытка печати уже завершена", nil)
				}
				return apperr.New(apperr.CodeValidation, fmt.Sprintf("Недопустимый переход попытки %s -> %s", attempt.Status, target), nil)
			}
		}
		if in.OSJobID != nil {
			attempt.OSJobID = in.OSJobID
		}
		if in.SubmittedAt != nil {
			attempt.SubmittedAt = in.SubmittedAt
		}
		if in.FinishedAt != nil {
			attempt.FinishedAt = in.FinishedAt
		}
		if in.ErrorCode != nil {
			attempt.ErrorCode = in.ErrorCode
		}
		if in.ErrorMessage != nil {
			attempt.ErrorMessage = in.ErrorMessage
		}
		if in.RawStatus != nil {
			attempt.RawStatus = in.RawStatus
		}
		attempt.Status = target
		if (target == contracts.AttemptSubmitted || target == contracts.AttemptProcessing) && attempt.SubmittedAt == nil {
			attempt.SubmittedAt = &now
		}
		if contracts.IsTerminalAttemptStatus(target) && attempt.FinishedAt == nil {
			attempt.FinishedAt = &now
		}
		var rawJSON []byte
		if attempt.RawStatus != nil {
			rawJSON, _ = json.Marshal(attempt.RawStatus)
		}
		_, err = tx.Exec(ctx, `UPDATE print_attempts SET status=$2, os_job_id=$3, submitted_at=$4, finished_at=$5,
			error_code=$6, error_message=$7, raw_status=$8::jsonb WHERE id=$1`,
			attempt.ID, string(attempt.Status), attempt.OSJobID, attempt.SubmittedAt, attempt.FinishedAt,
			attempt.ErrorCode, attempt.ErrorMessage, nullJSON(rawJSON))
		if err != nil {
			return err
		}

		newRev := j.Revision
		jobStatus := j.Status
		switch target {
		case contracts.AttemptCompleted:
			if j.Status == contracts.JobPrinting || j.Status == contracts.JobFailed || j.Status == contracts.JobReceived {
				if err := contracts.TransitionJob(j.Status, contracts.JobCompleted); err != nil {
					return apperr.New(apperr.CodeJobTerminal, "Задание уже завершено", nil)
				}
				jobStatus = contracts.JobCompleted
				newRev++
				removeKeys = append(removeKeys, j.SourceStorageKey, j.PDFStorageKey)
				_, err = tx.Exec(ctx, `UPDATE print_jobs SET status='completed', revision=$2, updated_at=$3, completed_at=$3,
					deleted_at=$3, source_storage_key=NULL, pdf_storage_key=NULL WHERE id=$1`, jobID, newRev, now)
				if err != nil {
					return err
				}
				if err := s.recordFileDeletionTx(ctx, tx, j.SourceStorageKey, j.PDFStorageKey, now); err != nil {
					return err
				}
				if err := s.insertEvent(ctx, tx, jobID, "completed", "pc", pcID, string(j.Status), string(contracts.JobCompleted), newRev, map[string]any{
					"attempt_id": attempt.ID, "os_job_id": attempt.OSJobID, "spooler_processed": true,
				}, now); err != nil {
					return err
				}
				text := fmt.Sprintf("Задание «%s» обработано системным спулером (печать завершена). Файлы удалены.", j.SourceFilename)
				if err := s.notifyUser(ctx, tx, j, "completed", text, nil, now); err != nil {
					return err
				}
			}
		case contracts.AttemptFailed, contracts.AttemptCancelled:
			if j.Status == contracts.JobPrinting {
				jobStatus = contracts.JobFailed
				newRev++
				_, err = tx.Exec(ctx, `UPDATE print_jobs SET status='failed', revision=$2, updated_at=$3 WHERE id=$1`, jobID, newRev, now)
				if err != nil {
					return err
				}
				if err := s.insertEvent(ctx, tx, jobID, "failed", "pc", pcID, string(j.Status), string(contracts.JobFailed), newRev, map[string]any{
					"attempt_id": attempt.ID, "error_code": attempt.ErrorCode, "error_message": attempt.ErrorMessage,
				}, now); err != nil {
					return err
				}
				reason := "ошибка печати"
				if attempt.ErrorMessage != nil && *attempt.ErrorMessage != "" {
					reason = *attempt.ErrorMessage
				}
				text := fmt.Sprintf("Не удалось напечатать задание «%s»: %s. Файл сохранён, можно повторить печать вручную на ПК.", j.SourceFilename, reason)
				if err := s.notifyUser(ctx, tx, j, "failed:"+attempt.ID, text, nil, now); err != nil {
					return err
				}
			}
		case contracts.AttemptUnknown:
			if j.Status == contracts.JobPrinting {
				if err := s.insertEvent(ctx, tx, jobID, "attempt_unknown", "pc", pcID, string(j.Status), string(j.Status), newRev, map[string]any{
					"attempt_id": attempt.ID,
				}, now); err != nil {
					return err
				}
			}
		}
		_ = jobStatus
		job, err = s.getJobTx(ctx, tx, jobID, false)
		return err
	})
	if err != nil {
		return contracts.PrintAttempt{}, contracts.Job{}, err
	}
	if len(removeKeys) > 0 {
		s.deleteStoredFiles(ctx, removeKeys...)
	}
	return attempt, job, nil
}

func nullJSON(b []byte) any {
	if len(b) == 0 {
		return nil
	}
	return string(b)
}

// DeleteForDevice handles DELETE /device/jobs/{id} (idempotent).
func (s *Service) DeleteForDevice(ctx context.Context, pcID, jobID string) (contracts.Job, error) {
	now := s.now().UTC()
	var job contracts.Job
	var srcKey, pdfKey *string
	err := db.RunInTx(ctx, s.pool, func(tx pgx.Tx) error {
		j, err := s.getJobTx(ctx, tx, jobID, true)
		if err != nil {
			return err
		}
		if j.PCID == nil || *j.PCID != pcID {
			return apperr.New(apperr.CodeNotFound, "задание не найдено", nil)
		}
		if j.Status == contracts.JobDeletedOnPC {
			job = j
			return nil
		}
		if j.Status == contracts.JobPrinting {
			return apperr.New(apperr.CodeJobTerminal, "Нельзя удалить задание во время печати", nil)
		}
		if j.Status != contracts.JobReceived && j.Status != contracts.JobFailed && j.Status != contracts.JobQueued {
			if contracts.IsTerminalJobStatus(j.Status) {
				// Already completed/cancelled/expired; files are already gone.
				job = j
				return nil
			}
		}
		if j.PCReceivedAt == nil {
			return apperr.New(apperr.CodeValidation, "Задание ещё не получено ПК", nil)
		}
		srcKey, pdfKey = j.SourceStorageKey, j.PDFStorageKey
		newRev := j.Revision + 1
		_, err = tx.Exec(ctx, `UPDATE print_jobs SET status='deleted_on_pc', revision=$2, updated_at=$3, deleted_at=$3,
			source_storage_key=NULL, pdf_storage_key=NULL WHERE id=$1`, jobID, newRev, now)
		if err != nil {
			return err
		}
		if err := s.recordFileDeletionTx(ctx, tx, srcKey, pdfKey, now); err != nil {
			return err
		}
		if err := s.insertEvent(ctx, tx, jobID, "deleted_on_pc", "pc", pcID, string(j.Status), string(contracts.JobDeletedOnPC), newRev, nil, now); err != nil {
			return err
		}
		text := fmt.Sprintf("Задание «%s» удалено на ПК печати.", j.SourceFilename)
		if err := s.notifyUser(ctx, tx, j, "deleted_on_pc", text, nil, now); err != nil {
			return err
		}
		job, err = s.getJobTx(ctx, tx, jobID, false)
		return err
	})
	if err != nil {
		return contracts.Job{}, err
	}
	s.deleteStoredFiles(ctx, srcKey, pdfKey)
	return job, nil
}

// BatchEventResult is the per-event outcome of POST /device/events/batch.
type BatchEventResult struct {
	EventID   string         `json:"event_id"`
	Status    string         `json:"status"` // accepted | duplicate | conflict | error
	Code      string         `json:"code,omitempty"`
	Message   string         `json:"message,omitempty"`
	Job       *contracts.Job `json:"job,omitempty"`
	Conflict  map[string]any `json:"conflict,omitempty"`
	AttemptID string         `json:"attempt_id,omitempty"`
}

// ProcessEventBatch processes offline events idempotently by event_id.
func (s *Service) ProcessEventBatch(ctx context.Context, pcID string, events []contracts.LocalOutboxEvent) ([]BatchEventResult, error) {
	results := make([]BatchEventResult, 0, len(events))
	for _, ev := range events {
		res := s.processOneEvent(ctx, pcID, ev)
		results = append(results, res)
	}
	return results, nil
}

func classifyError(err error) BatchEventResult {
	res := BatchEventResult{Status: "error"}
	ae, ok := apperr.As(err)
	if !ok {
		res.Code = apperr.CodeInternal
		res.Message = "внутренняя ошибка"
		return res
	}
	res.Code, res.Message = ae.Code, ae.Message
	switch ae.Code {
	case apperr.CodeOfflineRevConflict, apperr.CodeRevisionConflict, apperr.CodeSyncConflict, apperr.CodeCapabilitiesStale, apperr.CodeControlTransferred:
		res.Status = "conflict"
	}
	if ae.Details != nil {
		res.Conflict = ae.Details
		if j, ok := ae.Details["job"]; ok {
			if jm, ok := j.(contracts.Job); ok {
				res.Job = &jm
			}
		}
	}
	return res
}

func (s *Service) processOneEvent(ctx context.Context, pcID string, ev contracts.LocalOutboxEvent) BatchEventResult {
	now := s.now().UTC()
	if ev.EventID == "" || ev.JobID == "" {
		return BatchEventResult{EventID: ev.EventID, Status: "error", Code: apperr.CodeValidation, Message: "event_id и job_id обязательны"}
	}
	// Duplicate delivery: return previously stored result.
	var stored []byte
	err := s.pool.QueryRow(ctx, `SELECT result FROM device_inbound_events WHERE pc_id=$1 AND event_id=$2`, pcID, ev.EventID).Scan(&stored)
	if err == nil {
		var prev BatchEventResult
		if json.Unmarshal(stored, &prev) == nil {
			if prev.Status == "accepted" || prev.Status == "conflict" {
				prev.Status = "duplicate_" + prev.Status
			}
			prev.EventID = ev.EventID
			return prev
		}
		return BatchEventResult{EventID: ev.EventID, Status: "duplicate"}
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return BatchEventResult{EventID: ev.EventID, Status: "error", Code: apperr.CodeInternal, Message: "ошибка чтения события"}
	}
	idem := ev.IdempotencyKey
	if idem == "" {
		idem = "event:" + ev.EventID
	}
	var res BatchEventResult
	res.EventID = ev.EventID
	switch ev.EventType {
	case contracts.LocalEventClaim:
		var local json.RawMessage
		if raw, ok := ev.Payload["local_settings"]; ok {
			if b, err := json.Marshal(raw); err == nil {
				local = b
			}
		}
		localPrinter, _ := ev.Payload["local_printer_id"].(string)
		j, err := s.Claim(ctx, pcID, ev.JobID, ClaimInput{
			ExpectedRevision: ev.Revision, IdempotencyKey: idem, BaseRevision: ev.BaseRevision,
			LocalPrinterID: localPrinter, LocalSettings: &local,
		})
		if err != nil {
			res = classifyError(err)
			res.EventID = ev.EventID
			// merge job if available
			if j.ID != "" {
				res.Job = &j
			}
		} else {
			res.Status = "accepted"
			res.Job = &j
		}
	case contracts.LocalEventSettingsChanged:
		j, err := s.processOfflineSettings(ctx, pcID, ev, idem, now)
		if err != nil {
			res = classifyError(err)
			res.EventID = ev.EventID
			if j.ID != "" {
				res.Job = &j
			}
		} else {
			res.Status = "accepted"
			res.Job = &j
		}
	case contracts.LocalEventReceived:
		var payload struct {
			PDFSHA256    string `json:"pdf_sha256"`
			LocalStorage *bool  `json:"local_storage_confirmed"`
		}
		raw, _ := json.Marshal(ev.Payload)
		_ = json.Unmarshal(raw, &payload)
		ok := payload.LocalStorage == nil || *payload.LocalStorage
		j, err := s.MarkReceived(ctx, pcID, ev.JobID, ReceivedInput{
			IdempotencyKey: idem, Revision: ev.Revision, PDFSHA256: payload.PDFSHA256, LocalStorageOK: ok,
		})
		if err != nil {
			res = classifyError(err)
			res.EventID = ev.EventID
		} else {
			res.Status = "accepted"
			res.Job = &j
		}
	case contracts.LocalEventAttemptStarted:
		a, j, err := s.CreateAttempt(ctx, pcID, ev.JobID, idem)
		if err != nil {
			res = classifyError(err)
			res.EventID = ev.EventID
		} else {
			res.Status = "accepted"
			res.Job = &j
			res.AttemptID = a.ID
		}
	case contracts.LocalEventAttemptStatus:
		raw, _ := json.Marshal(ev.Payload)
		var patch AttemptPatch
		_ = json.Unmarshal(raw, &patch)
		attemptID, _ := ev.Payload["attempt_id"].(string)
		if attemptID == "" {
			res.Status = "error"
			res.Code = apperr.CodeValidation
			res.Message = "attempt_id обязателен"
			break
		}
		_, j, err := s.PatchAttempt(ctx, pcID, ev.JobID, attemptID, patch)
		if err != nil {
			res = classifyError(err)
			res.EventID = ev.EventID
		} else {
			res.Status = "accepted"
			res.Job = &j
		}
	case contracts.LocalEventDelete:
		j, err := s.DeleteForDevice(ctx, pcID, ev.JobID)
		if err != nil {
			res = classifyError(err)
			res.EventID = ev.EventID
		} else {
			res.Status = "accepted"
			res.Job = &j
		}
	case contracts.LocalEventExpiry:
		j, err := s.ExpireJob(ctx, ev.JobID, "pc", pcID, now)
		if err != nil {
			res = classifyError(err)
			res.EventID = ev.EventID
		} else {
			res.Status = "accepted"
			res.Job = &j
		}
	default:
		res.Status = "error"
		res.Code = apperr.CodeValidation
		res.Message = "неизвестный тип события"
	}
	// Record inbound event result (including conflicts) for idempotent replays.
	if b, err := json.Marshal(res); err == nil {
		_, _ = s.pool.Exec(ctx, `INSERT INTO device_inbound_events(pc_id, event_id, result, received_at) VALUES ($1,$2,$3::jsonb,$4)
			ON CONFLICT (pc_id, event_id) DO NOTHING`, pcID, ev.EventID, string(b), now)
	}
	return res
}

func (s *Service) processOfflineSettings(ctx context.Context, pcID string, ev contracts.LocalOutboxEvent, idem string, now time.Time) (contracts.Job, error) {
	rawPayload, _ := json.Marshal(ev.Payload)
	var p struct {
		PrinterID        string                  `json:"printer_id"`
		CapabilitiesHash string                  `json:"capabilities_hash"`
		Settings         contracts.PrintSettings `json:"settings"`
		LocalPrinterID   string                  `json:"local_printer_id,omitempty"`
	}
	if err := json.Unmarshal(rawPayload, &p); err != nil {
		return contracts.Job{}, apperr.New(apperr.CodeValidation, "некорректный payload settings_changed", nil)
	}
	expected := ev.BaseRevision
	if expected == 0 {
		expected = ev.Revision
	}
	var conflictErr error
	var job contracts.Job
	err := db.RunInTx(ctx, s.pool, func(tx pgx.Tx) error {
		j, err := s.getJobTx(ctx, tx, ev.JobID, true)
		if err != nil {
			return err
		}
		if j.PCID == nil || *j.PCID != pcID {
			return apperr.New(apperr.CodeNotFound, "задание не найдено", nil)
		}
		if expected != j.Revision {
			localPrinter := p.LocalPrinterID
			if localPrinter == "" {
				localPrinter = p.PrinterID
			}
			res := claimResult{
				Status: "conflict", Code: apperr.CodeOfflineRevConflict,
				Message:      "Офлайн-изменения основаны на устаревшей ревизии. Требуется сверка на ПК.",
				BaseRevision: expected, ServerRevision: j.Revision,
				ServerPrinterID: j.PrinterID, LocalPrinterID: localPrinter, ServerOwner: j.SettingsOwner,
			}
			serverSettings := j.Settings
			res.ServerSettings = &serverSettings
			localSettingsRaw, _ := json.Marshal(p.Settings)
			res.LocalSettings = localSettingsRaw
			resRaw, _ := json.Marshal(res)
			if _, err := tx.Exec(ctx, `UPDATE print_jobs SET sync_conflict=TRUE, updated_at=$2,
				claim_result=CASE WHEN claim_result IS NULL THEN $3::jsonb ELSE claim_result END WHERE id=$1`, ev.JobID, now, string(resRaw)); err != nil {
				return err
			}
			if err := s.insertEvent(ctx, tx, ev.JobID, "offline_revision_conflict", "pc", pcID, string(j.Status), string(j.Status), j.Revision, map[string]any{
				"server_revision": j.Revision, "base_revision": expected,
				"server_settings": j.Settings, "server_printer_id": j.PrinterID,
				"server_owner":   j.SettingsOwner,
				"local_settings": p.Settings, "local_printer_id": localPrinter,
			}, now); err != nil {
				return err
			}
			conflictErr = conflictFromResult(res, j)
			job = j
			return nil
		}
		// Synchronized state: apply as regular device settings update in-tx.
		upd, uerr := s.updateSettingsDeviceTx(ctx, tx, pcID, ev.JobID, SettingsInput{
			ExpectedRevision: expected, PrinterID: p.PrinterID, CapabilitiesHash: p.CapabilitiesHash, Settings: p.Settings,
		}, now)
		if uerr != nil {
			if ae, ok := apperr.As(uerr); ok && (ae.Code == apperr.CodeRevisionConflict || ae.Code == apperr.CodeCapabilitiesStale) {
				conflictErr = uerr
				return nil
			}
			return uerr
		}
		job = upd
		return nil
	})
	if err != nil {
		return contracts.Job{}, err
	}
	if conflictErr != nil {
		return job, conflictErr
	}
	return job, nil
}
