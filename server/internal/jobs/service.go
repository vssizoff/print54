// Package jobs implements the print job application service: creation,
// Telegram-side configuration/confirmation, PC delivery/receipt, print
// attempts, offline outbox processing, expiry and retention.
package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"printsystem/contracts"
	"printsystem/server/internal/apperr"
	"printsystem/server/internal/db"
	"printsystem/server/internal/devices"
	"printsystem/server/internal/printers"
	"printsystem/server/internal/storage"
	"printsystem/server/internal/telegramoutbox"
)

type Service struct {
	pool      *pgxpool.Pool
	store     *storage.Store
	outbox    *telegramoutbox.Outbox
	devices   *devices.Service
	printers  *printers.Service
	log       *slog.Logger
	now       func() time.Time
	publicURL string
	expiry    time.Duration
	warning   time.Duration
	history   time.Duration
	lease     time.Duration
}

type Options struct {
	Store      *storage.Store
	Outbox     *telegramoutbox.Outbox
	Devices    *devices.Service
	Printers   *printers.Service
	Log        *slog.Logger
	PublicURL  string
	Expiration time.Duration
	Warning    time.Duration
	History    time.Duration
	Lease      time.Duration
}

func New(pool *pgxpool.Pool, o Options) *Service {
	if o.Log == nil {
		o.Log = slog.Default()
	}
	if o.Expiration <= 0 {
		o.Expiration = 7 * 24 * time.Hour
	}
	if o.Warning <= 0 {
		o.Warning = 24 * time.Hour
	}
	if o.History <= 0 {
		o.History = 90 * 24 * time.Hour
	}
	if o.Lease <= 0 {
		o.Lease = contracts.DefaultConnectionLease
	}
	return &Service{
		pool: pool, store: o.Store, outbox: o.Outbox, devices: o.Devices, printers: o.Printers,
		log: o.Log, now: time.Now, publicURL: strings.TrimRight(o.PublicURL, "/"),
		expiry: o.Expiration, warning: o.Warning, history: o.History, lease: o.Lease,
	}
}

// WithClock is intended for tests.
func (s *Service) WithClock(fn func() time.Time) { s.now = fn }

func (s *Service) Now() time.Time { return s.now().UTC() }

const jobCols = `j.id, j.user_telegram_id, j.pc_id, j.printer_id, j.source_filename, j.source_mime,
	j.source_size, j.source_sha256, j.source_storage_key, j.pdf_sha256, j.pdf_storage_key,
	j.page_count, j.settings, j.settings_schema_version, j.capabilities_hash, j.revision, j.status,
	j.settings_owner, j.pc_received_at, j.pc_claimed_at, j.created_at, j.updated_at, j.expires_at,
	j.expiry_warning_sent_at, j.completed_at, j.deleted_at, j.sync_conflict, j.telegram_chat_id, j.telegram_message_id`

func scanJob(row pgx.Row) (contracts.Job, error) {
	var j contracts.Job
	var settingsRaw []byte
	err := row.Scan(&j.ID, &j.UserTelegramID, &j.PCID, &j.PrinterID, &j.SourceFilename, &j.SourceMIME,
		&j.SourceSize, &j.SourceSHA256, &j.SourceStorageKey, &j.PDFSHA256, &j.PDFStorageKey,
		&j.PageCount, &settingsRaw, &j.SettingsSchemaVersion, &j.CapabilitiesHash, &j.Revision, &j.Status,
		&j.SettingsOwner, &j.PCReceivedAt, &j.PCClaimedAt, &j.CreatedAt, &j.UpdatedAt, &j.ExpiresAt,
		&j.ExpiryWarningSentAt, &j.CompletedAt, &j.DeletedAt, &j.SyncConflict, &j.TelegramChatID, &j.TelegramMessageID)
	if err != nil {
		return j, err
	}
	if len(settingsRaw) > 0 {
		if err := json.Unmarshal(settingsRaw, &j.Settings); err != nil {
			return j, fmt.Errorf("decode job settings: %w", err)
		}
	}
	if j.Settings.VendorOptions == nil {
		j.Settings.VendorOptions = map[string]any{}
	}
	return j, nil
}

func (s *Service) getJobTx(ctx context.Context, q db.Q, id string, forUpdate bool) (contracts.Job, error) {
	sql := `SELECT ` + jobCols + ` FROM print_jobs j WHERE j.id=$1`
	if forUpdate {
		sql += ` FOR UPDATE`
	}
	j, err := scanJob(q.QueryRow(ctx, sql, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return j, apperr.New(apperr.CodeNotFound, "задание не найдено", nil)
	}
	return j, err
}

// GetForUser returns a job only when owned by userID.
func (s *Service) GetForUser(ctx context.Context, userID int64, id string) (contracts.Job, error) {
	j, err := s.getJobTx(ctx, s.pool, id, false)
	if err != nil {
		return j, err
	}
	if j.UserTelegramID != userID {
		return contracts.Job{}, apperr.New(apperr.CodeNotFound, "задание не найдено", nil)
	}
	return j, nil
}

func (s *Service) ListForUser(ctx context.Context, userID int64, limit int) ([]contracts.Job, error) {
	if limit <= 0 || limit > 100 {
		limit = 50
	}
	rows, err := s.pool.Query(ctx, `SELECT `+jobCols+` FROM print_jobs j WHERE j.user_telegram_id=$1 ORDER BY j.created_at DESC LIMIT $2`, userID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []contracts.Job{}
	for rows.Next() {
		j, err := scanJob(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

func (s *Service) ListAll(ctx context.Context, limit int) ([]contracts.Job, error) {
	if limit <= 0 || limit > 200 {
		limit = 100
	}
	rows, err := s.pool.Query(ctx, `SELECT `+jobCols+` FROM print_jobs j ORDER BY j.created_at DESC LIMIT $1`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []contracts.Job
	for rows.Next() {
		j, err := scanJob(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

// JobView is the API response for GET /miniapp/jobs/{id}.
type JobView struct {
	Job             contracts.Job              `json:"job"`
	Status          contracts.JobStatus        `json:"status"`
	Revision        int64                      `json:"revision"`
	SettingsOwner   contracts.SettingsOwner    `json:"settings_owner"`
	Settings        contracts.PrintSettings    `json:"settings"`
	Editable        bool                       `json:"editable"`
	EditBlockReason string                     `json:"edit_block_reason,omitempty"`
	Printer         *printers.PublishedPrinter `json:"printer,omitempty"`
}

func (s *Service) ViewForUser(ctx context.Context, userID int64, id string) (JobView, error) {
	j, err := s.GetForUser(ctx, userID, id)
	if err != nil {
		return JobView{}, err
	}
	now := s.now()
	var leaseUntil *time.Time
	if j.PCID != nil {
		leaseUntil, _, _ = s.devices.LeaseInfo(ctx, nil, *j.PCID)
	}
	ok, reason := contracts.CanTelegramEdit(j, now, leaseUntil)
	v := JobView{Job: j, Status: j.Status, Revision: j.Revision, SettingsOwner: j.SettingsOwner, Settings: j.Settings, Editable: ok, EditBlockReason: reason}
	if j.PrinterID != nil {
		if p, err := s.printers.Get(ctx, nil, *j.PrinterID); err == nil {
			v.Printer = &printers.PublishedPrinter{
				PrinterID: p.ID, PrinterName: p.DisplayName, SystemName: p.SystemName, PCID: p.PCID,
				CapabilitiesHash: p.CapabilitiesHash, Capabilities: p.Capabilities, LastSeenAt: p.LastSeenAt,
			}
		}
	}
	return v, nil
}

// CreateInput is passed by the Telegram bot after conversion.
type CreateInput struct {
	UserID         int64
	ChatID         int64
	SourceFilename string
	SourceMIME     string
	SourceData     []byte
	PDF            []byte
	PageCount      int
	SourceSHA256   string
	PDFSHA256      string
}

// Create stores the source/PDF objects and creates a job in awaiting_configuration.
func (s *Service) Create(ctx context.Context, in CreateInput) (contracts.Job, error) {
	now := s.now().UTC()
	filename := contracts.SanitizeFilename(in.SourceFilename)
	if filename == "" {
		filename = "document"
	}
	srcKey := storage.NewKey()
	if _, _, err := s.store.WriteAtomic(srcKey, strings.NewReader(string(in.SourceData))); err != nil {
		return contracts.Job{}, fmt.Errorf("store source: %w", err)
	}
	pdfKey := storage.NewKey()
	if _, _, err := s.store.WriteAtomic(pdfKey, strings.NewReader(string(in.PDF))); err != nil {
		_ = s.store.Delete(srcKey)
		return contracts.Job{}, fmt.Errorf("store pdf: %w", err)
	}
	settings := contracts.DefaultPrintSettings()
	settingsRaw, _ := json.Marshal(settings)
	id := uuid.NewString()
	var job contracts.Job
	err := db.RunInTx(ctx, s.pool, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO print_jobs(id, user_telegram_id, source_filename, source_mime, source_size,
			source_sha256, source_storage_key, pdf_sha256, pdf_storage_key, page_count, settings,
			settings_schema_version, capabilities_hash, revision, status, settings_owner, created_at, updated_at,
			expires_at, telegram_chat_id)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11::jsonb,$12,'',1,'awaiting_configuration','telegram',$13,$13,$14,$15)`,
			id, in.UserID, filename, in.SourceMIME, int64(len(in.SourceData)), in.SourceSHA256, srcKey,
			in.PDFSHA256, pdfKey, in.PageCount, string(settingsRaw), contracts.SettingsSchemaVersion,
			now, now.Add(s.expiry), in.ChatID)
		if err != nil {
			return err
		}
		if err := s.insertEvent(ctx, tx, id, "created", "user", fmt.Sprint(in.UserID), "", string(contracts.JobAwaitingConfiguration), 1, map[string]any{
			"page_count": in.PageCount, "source_filename": filename,
		}, now); err != nil {
			return err
		}
		job, err = s.getJobTx(ctx, tx, id, false)
		return err
	})
	if err != nil {
		_ = s.store.Delete(srcKey)
		_ = s.store.Delete(pdfKey)
		return contracts.Job{}, err
	}
	return job, nil
}

func (s *Service) insertEvent(ctx context.Context, q db.Q, jobID, eventType, actorType, actorID, from, to string, revision int64, payload map[string]any, now time.Time) error {
	if payload == nil {
		payload = map[string]any{}
	}
	raw, _ := json.Marshal(payload)
	var fromArg, toArg any
	if from != "" {
		fromArg = from
	}
	if to != "" {
		toArg = to
	}
	var actorArg any
	if actorID != "" {
		actorArg = actorID
	}
	_, err := q.Exec(ctx, `INSERT INTO print_job_events(job_id, event_type, actor_type, actor_id, from_status, to_status, revision, payload, created_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8::jsonb,$9)`, jobID, eventType, actorType, actorArg, fromArg, toArg, revision, string(raw), now)
	return err
}

// SettingsInput is the validated settings update for either channel.
type SettingsInput struct {
	ExpectedRevision int64
	PrinterID        string
	CapabilitiesHash string
	Settings         contracts.PrintSettings
}

func (s *Service) validatePrinterSettings(ctx context.Context, q db.Q, current *contracts.Job, in SettingsInput) (contracts.Printer, contracts.PrintSettings, error) {
	p, err := s.printers.Get(ctx, q, in.PrinterID)
	if err != nil {
		if ae, ok := apperr.As(err); ok && ae.Code == apperr.CodeNotFound {
			return p, contracts.PrintSettings{}, apperr.New(apperr.CodePrinterUnavailable, "Принтер недоступен", nil)
		}
		return p, contracts.PrintSettings{}, err
	}
	if !p.Published || !p.Installed {
		return p, contracts.PrintSettings{}, apperr.New(apperr.CodePrinterUnavailable, "Принтер не опубликован или отсутствует в системе", nil)
	}
	if !p.Capabilities.Usable() {
		return p, contracts.PrintSettings{}, apperr.New(apperr.CodePrinterUnavailable, "Возможности драйвера принтера недоступны. Выберите другой принтер или настройте печать на ПК.", nil)
	}
	// PC must not be revoked.
	var revoked *time.Time
	if err := q.QueryRow(ctx, `SELECT revoked_at FROM print_nodes WHERE id=$1`, p.PCID).Scan(&revoked); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return p, contracts.PrintSettings{}, apperr.New(apperr.CodePrinterUnavailable, "ПК принтера не найден", nil)
		}
		return p, contracts.PrintSettings{}, err
	}
	if revoked != nil {
		return p, contracts.PrintSettings{}, apperr.New(apperr.CodePrinterUnavailable, "ПК принтера отозван", nil)
	}
	if current != nil && current.PCID != nil && *current.PCID != p.PCID {
		// Both channels only allow switching within the same PC once assigned.
		return p, contracts.PrintSettings{}, apperr.New(apperr.CodeValidation, "Смена принтера на другой ПК запрещена", nil)
	}
	if in.CapabilitiesHash != "" && in.CapabilitiesHash != p.CapabilitiesHash {
		return p, contracts.PrintSettings{}, apperr.WithStatus(apperr.CodeCapabilitiesStale, "Возможности принтера изменились. Обновите страницу.",
			statusConflict, map[string]any{
				"printer_id": p.ID, "capabilities_hash": p.CapabilitiesHash, "capabilities": p.Capabilities,
			})
	}
	settings := in.Settings
	if settings.VendorOptions == nil {
		settings.VendorOptions = map[string]any{}
	}
	if settings.Pages.Ranges == nil {
		settings.Pages.Ranges = []contracts.PageRange{}
	}
	pageCount := 0
	if current != nil {
		pageCount = current.PageCount
	}
	validated, verr := contracts.ValidateSettings(p.Capabilities, settings, pageCount)
	if verr != nil {
		var details map[string]any
		if ve, ok := verr.(*contracts.ValidationError); ok {
			details = map[string]any{"errors": ve.Errors}
		}
		return p, settings, apperr.New(apperr.CodeValidation, "Некорректные настройки печати: "+verr.Error(), details)
	}
	return p, validated, nil
}

const statusConflict = 409

// UpdateSettingsForUser handles PUT /miniapp/jobs/{id}/settings.
func (s *Service) UpdateSettingsForUser(ctx context.Context, userID int64, jobID string, in SettingsInput) (JobView, error) {
	now := s.now().UTC()
	err := db.RunInTx(ctx, s.pool, func(tx pgx.Tx) error {
		j, err := s.getJobTx(ctx, tx, jobID, true)
		if err != nil {
			return err
		}
		if j.UserTelegramID != userID {
			return apperr.New(apperr.CodeNotFound, "задание не найдено", nil)
		}
		var leaseUntil *time.Time
		if j.PCID != nil {
			leaseUntil, _, err = s.devices.LeaseInfo(ctx, tx, *j.PCID)
			if err != nil {
				return err
			}
		}
		if ok, reason := contracts.CanTelegramEdit(j, now, leaseUntil); !ok {
			return editPolicyError(reason)
		}
		if in.ExpectedRevision != j.Revision {
			return apperr.WithStatus(apperr.CodeRevisionConflict, "Задание было изменено. Обновите данные.", statusConflict, map[string]any{
				"current_revision": j.Revision, "job": j,
			})
		}
		p, settings, err := s.validatePrinterSettings(ctx, tx, &j, in)
		if err != nil {
			return err
		}
		settingsRaw, _ := json.Marshal(settings)
		newRev := j.Revision + 1
		_, err = tx.Exec(ctx, `UPDATE print_jobs SET pc_id=$2, printer_id=$3, settings=$4::jsonb, capabilities_hash=$5,
			revision=$6, updated_at=$7 WHERE id=$1`, jobID, p.PCID, p.ID, string(settingsRaw), p.CapabilitiesHash, newRev, now)
		if err != nil {
			return err
		}
		if err := s.insertEvent(ctx, tx, jobID, "settings_updated", "user", fmt.Sprint(userID), string(j.Status), string(j.Status), newRev, map[string]any{
			"printer_id": p.ID, "capabilities_hash": p.CapabilitiesHash, "settings": settings,
		}, now); err != nil {
			return err
		}
		if j.Status == contracts.JobQueued {
			if err := s.devices.AppendEvent(ctx, tx, p.PCID, contracts.EventJobUpdated, jobID, map[string]any{"revision": newRev}, now); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return JobView{}, err
	}
	return s.ViewForUser(ctx, userID, jobID)
}

func editPolicyError(reason string) error {
	switch reason {
	case "CONTROL_ALREADY_TRANSFERRED":
		return apperr.New(apperr.CodeControlTransferred, "Настройки задания уже переданы ПК печати", nil)
	case "JOB_TERMINAL":
		return apperr.New(apperr.CodeJobTerminal, "Задание уже завершено или печатается", nil)
	case "JOB_EXPIRED":
		return apperr.New(apperr.CodeJobExpired, "Срок хранения задания истёк", nil)
	case "PC_UNAVAILABLE":
		return apperr.New(apperr.CodePCUnavailable, "ПК печати недоступен. Редактирование временно заблокировано до синхронизации.", nil)
	}
	return apperr.New(apperr.CodeValidation, "Редактирование недоступно: "+reason, nil)
}

// ConfirmInput is the body of POST /miniapp/jobs/{id}/confirm.
type ConfirmInput struct {
	ExpectedRevision int64
	IdempotencyKey   string
}

// Confirm validates final state, moves awaiting_configuration -> queued inside
// one transaction and enqueues PC + Telegram side effects through outboxes.
func (s *Service) Confirm(ctx context.Context, userID int64, jobID string, in ConfirmInput) (contracts.Job, error) {
	now := s.now().UTC()
	var job contracts.Job
	err := db.RunInTx(ctx, s.pool, func(tx pgx.Tx) error {
		j, err := s.getJobTx(ctx, tx, jobID, true)
		if err != nil {
			return err
		}
		if j.UserTelegramID != userID {
			return apperr.New(apperr.CodeNotFound, "задание не найдено", nil)
		}
		// Idempotent replay of the exact confirm request.
		if in.IdempotencyKey != "" {
			var storedKey *string
			if err := tx.QueryRow(ctx, `SELECT confirm_idempotency_key FROM print_jobs WHERE id=$1`, jobID).Scan(&storedKey); err != nil {
				return err
			}
			if storedKey != nil && *storedKey == in.IdempotencyKey {
				job = j
				return nil
			}
		}
		if j.Status != contracts.JobAwaitingConfiguration {
			if contracts.IsTerminalJobStatus(j.Status) {
				return editPolicyError("JOB_TERMINAL")
			}
			// Already confirmed earlier (e.g. retry without key).
			job = j
			return nil
		}
		if !now.Before(j.ExpiresAt) {
			return editPolicyError("JOB_EXPIRED")
		}
		if in.ExpectedRevision != 0 && in.ExpectedRevision != j.Revision {
			return apperr.WithStatus(apperr.CodeRevisionConflict, "Задание было изменено. Обновите данные.", statusConflict, map[string]any{
				"current_revision": j.Revision, "job": j,
			})
		}
		if j.PrinterID == nil || j.PCID == nil {
			return apperr.New(apperr.CodeValidation, "Сначала выберите принтер и настройки", nil)
		}
		p, settings, err := s.validatePrinterSettings(ctx, tx, &j, SettingsInput{
			PrinterID: *j.PrinterID, CapabilitiesHash: j.CapabilitiesHash, Settings: j.Settings,
		})
		if err != nil {
			return err
		}
		newRev := j.Revision + 1
		settingsRaw, _ := json.Marshal(settings)
		_, err = tx.Exec(ctx, `UPDATE print_jobs SET status='queued', settings=$2::jsonb, revision=$3, updated_at=$4,
			confirm_idempotency_key=$5 WHERE id=$1`, jobID, string(settingsRaw), newRev, now, nullIfEmpty(in.IdempotencyKey))
		if err != nil {
			return err
		}
		if err := s.insertEvent(ctx, tx, jobID, "confirmed", "user", fmt.Sprint(userID), string(j.Status), string(contracts.JobQueued), newRev, map[string]any{
			"printer_id": p.ID, "settings": settings,
		}, now); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO user_printer_preferences(user_telegram_id, printer_id, capabilities_hash, settings, updated_at)
			VALUES ($1,$2,$3,$4::jsonb,$5)
			ON CONFLICT (user_telegram_id, printer_id) DO UPDATE SET capabilities_hash=EXCLUDED.capabilities_hash, settings=EXCLUDED.settings, updated_at=EXCLUDED.updated_at`,
			userID, p.ID, p.CapabilitiesHash, string(settingsRaw), now); err != nil {
			return err
		}
		if err := s.devices.AppendEvent(ctx, tx, p.PCID, contracts.EventJobAvailable, jobID, map[string]any{"revision": newRev, "printer_id": p.ID}, now); err != nil {
			return err
		}
		if j.TelegramChatID != nil {
			text := s.jobCardText(j, p, settings, "queued")
			markup := s.editMarkup(jobID)
			// Replace the "Настроить печать" prompt message when known.
			if err := s.outbox.EnqueueJob(ctx, tx, "job:"+jobID+":confirmed:card", *j.TelegramChatID, "sendMessage", map[string]any{
				"chat_id": *j.TelegramChatID, "text": text, "disable_web_page_preview": true, "reply_markup": markup,
			}, jobID, now); err != nil {
				return err
			}
		}
		job, err = s.getJobTx(ctx, tx, jobID, false)
		return err
	})
	return job, err
}

func (s *Service) jobCardText(j contracts.Job, p contracts.Printer, settings contracts.PrintSettings, state string) string {
	stateText := map[string]string{
		"queued":    "В очереди на ПК печати",
		"received":  "ПК получил задание, ожидает оператора",
		"printing":  "Задание передано в печать",
		"completed": "Печать завершена (спулер обработал задание)",
		"failed":    "Ошибка печати",
		"deleted":   "Задание удалено на ПК",
		"expired":   "Срок хранения задания истёк",
	}[state]
	if stateText == "" {
		stateText = state
	}
	pages := "все"
	if settings.Pages.Mode == "ranges" && len(settings.Pages.Ranges) > 0 {
		var parts []string
		for _, r := range settings.Pages.Ranges {
			if r.From == r.To {
				parts = append(parts, fmt.Sprint(r.From))
			} else {
				parts = append(parts, fmt.Sprintf("%d-%d", r.From, r.To))
			}
		}
		pages = "стр. " + strings.Join(parts, ", ")
	}
	return fmt.Sprintf("Задание: %s\nСтраниц в документе: %d\nПринтер: %s — %s\nНастройки: %d коп., %s, %s, %s\nСтатус: %s",
		j.SourceFilename, j.PageCount, p.DisplayName, p.SystemName, settings.Copies, pages,
		settings.Duplex, settings.ColorMode, stateText)
}

func (s *Service) miniappURL(jobID string) string {
	base := s.publicURL + "/miniapp/"
	if jobID == "" {
		return base
	}
	return base + "?job=" + jobID
}

func (s *Service) editMarkup(jobID string) map[string]any {
	return map[string]any{
		"inline_keyboard": [][]map[string]any{
			{{"text": "Изменить", "web_app": map[string]any{"url": s.miniappURL(jobID)}}},
		},
	}
}

// DeleteForUser handles DELETE /miniapp/jobs/{id}: allowed only before PC
// receipt and before printing.
func (s *Service) DeleteForUser(ctx context.Context, userID int64, jobID string) error {
	now := s.now().UTC()
	var srcKey, pdfKey *string
	var pcID *string
	err := db.RunInTx(ctx, s.pool, func(tx pgx.Tx) error {
		j, err := s.getJobTx(ctx, tx, jobID, true)
		if err != nil {
			return err
		}
		if j.UserTelegramID != userID {
			return apperr.New(apperr.CodeNotFound, "задание не найдено", nil)
		}
		if j.Status == contracts.JobCancelled {
			return nil // idempotent
		}
		if j.PCReceivedAt != nil || j.Status == contracts.JobReceived || j.Status == contracts.JobPrinting || j.Status == contracts.JobFailed {
			return apperr.New(apperr.CodeJobTerminal, "Задание уже получено ПК. Удалить его можно только на ПК.", nil)
		}
		if contracts.IsTerminalJobStatus(j.Status) {
			return apperr.New(apperr.CodeJobTerminal, "Задание уже завершено", nil)
		}
		if j.Status != contracts.JobAwaitingConfiguration && j.Status != contracts.JobQueued {
			return apperr.New(apperr.CodeJobTerminal, "Задание нельзя удалить в текущем статусе", nil)
		}
		srcKey, pdfKey, pcID = j.SourceStorageKey, j.PDFStorageKey, j.PCID
		newRev := j.Revision + 1
		_, err = tx.Exec(ctx, `UPDATE print_jobs SET status='cancelled', revision=$2, updated_at=$3, deleted_at=$3,
			source_storage_key=NULL, pdf_storage_key=NULL WHERE id=$1`, jobID, newRev, now)
		if err != nil {
			return err
		}
		if err := s.insertEvent(ctx, tx, jobID, "cancelled_by_user", "user", fmt.Sprint(userID), string(j.Status), string(contracts.JobCancelled), newRev, nil, now); err != nil {
			return err
		}
		if pcID != nil {
			if err := s.devices.AppendEvent(ctx, tx, *pcID, contracts.EventJobDeleted, jobID, map[string]any{"reason": "cancelled_by_user"}, now); err != nil {
				return err
			}
		}
		return s.recordFileDeletionTx(ctx, tx, srcKey, pdfKey, now)
	})
	if err != nil {
		return err
	}
	// Delete binary objects after the DB commit; failures are tracked for retry.
	s.deleteStoredFiles(ctx, srcKey, pdfKey)
	return nil
}

func (s *Service) deleteStoredFiles(ctx context.Context, keys ...*string) {
	for _, k := range keys {
		if k == nil || *k == "" {
			continue
		}
		if err := s.store.Delete(*k); err != nil {
			s.log.Warn("failed to delete stored file", "key", *k, "error", err)
			continue
		}
		_, _ = s.pool.Exec(ctx, `UPDATE file_cleanup SET deleted_at=$2 WHERE storage_key=$1 AND deleted_at IS NULL`, *k, s.now().UTC())
	}
}

func (s *Service) recordFileDeletionTx(ctx context.Context, q db.Q, srcKey, pdfKey *string, now time.Time) error {
	for _, k := range []*string{srcKey, pdfKey} {
		if k == nil || *k == "" {
			continue
		}
		_, err := q.Exec(ctx, `INSERT INTO file_cleanup(storage_key, created_at) VALUES ($1,$2)`, *k, now)
		if err != nil {
			return err
		}
	}
	return nil
}

func nullIfEmpty(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// notifyUser enqueues a Telegram notification for the job owner. It is a
// no-op when chat id is unknown.
func (s *Service) notifyUser(ctx context.Context, q db.Q, j contracts.Job, keySuffix, text string, markup any, now time.Time) error {
	if j.TelegramChatID == nil {
		return nil
	}
	params := map[string]any{
		"chat_id": *j.TelegramChatID, "text": text, "disable_web_page_preview": true,
	}
	if markup != nil {
		params["reply_markup"] = markup
	}
	return s.outbox.EnqueueJob(ctx, q, "job:"+j.ID+":"+keySuffix, *j.TelegramChatID, "sendMessage", params, j.ID, now)
}

// UpdateMessage enqueues an edit of the known job card message.
func (s *Service) updateMessage(ctx context.Context, q db.Q, j contracts.Job, keySuffix, text string, markup any, now time.Time) error {
	if j.TelegramChatID == nil || j.TelegramMessageID == nil {
		return nil
	}
	params := map[string]any{
		"chat_id": *j.TelegramChatID, "message_id": *j.TelegramMessageID, "text": text, "disable_web_page_preview": true,
	}
	if markup != nil {
		params["reply_markup"] = markup
	}
	return s.outbox.Enqueue(ctx, q, "job:"+j.ID+":"+keySuffix, *j.TelegramChatID, "editMessageText", params, now)
}
