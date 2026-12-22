package queue

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"

	"printsystem/contracts"
	"printsystem/desktop/service/internal/adapter"
	"printsystem/desktop/service/internal/apperr"
	"printsystem/desktop/service/internal/serverclient"
	"printsystem/desktop/service/internal/store"
)

// JobView is the operator-facing snapshot returned over local IPC. All policy
// decisions (can edit / can print / block reasons) are computed in the service,
// not in the Vue UI.
type JobView struct {
	Local              store.LocalJob       `json:"local"`
	Attempts           []store.LocalAttempt `json:"attempts"`
	LastAttempt        *store.LocalAttempt  `json:"last_attempt,omitempty"`
	Printer            *store.LocalPrinter  `json:"printer,omitempty"`
	Connected          bool                 `json:"connected"`
	LeaseActive        bool                 `json:"lease_active"`
	OfflineAllowed     bool                 `json:"offline_allowed"`
	NeedsClaim         bool                 `json:"needs_claim"`
	CanEdit            bool                 `json:"can_edit"`
	EditBlockReason    string               `json:"edit_block_reason,omitempty"`
	CanPrint           bool                 `json:"can_print"`
	PrintBlockReason   string               `json:"print_block_reason,omitempty"`
	CanDelete          bool                 `json:"can_delete"`
	DeleteBlockReason  string               `json:"delete_block_reason,omitempty"`
	CanPreview         bool                 `json:"can_preview"`
	PreviewBlockReason string               `json:"preview_block_reason,omitempty"`
	Expired            bool                 `json:"expired"`
}

type PrinterInfoView struct {
	store.LocalPrinter
	Available  bool   `json:"available"`
	StatusText string `json:"status_text"`
}

func printerStatusText(p store.LocalPrinter) string {
	if !p.Installed {
		return "Очередь не найдена в системе"
	}
	if p.LastError != "" {
		return "Возможности драйвера недоступны"
	}
	switch p.State {
	case contracts.PrinterReady:
		return "Готов"
	case contracts.PrinterBusy:
		return "Выполняет печать"
	case contracts.PrinterOffline:
		return "Не в сети"
	case contracts.PrinterStopped:
		return "Остановлен"
	case contracts.PrinterError:
		return "Ошибка принтера"
	default:
		return "Состояние неизвестно"
	}
}

func printerPrintable(p store.LocalPrinter) bool {
	if !p.Installed || p.LastError != "" || !p.Capabilities.Usable() {
		return false
	}
	return p.State == contracts.PrinterReady || p.State == contracts.PrinterBusy
}

func (e *Engine) findLocalPrinterByServerIDAnyLocked(serverID string) (store.LocalPrinter, bool) {
	if serverID == "" {
		return store.LocalPrinter{}, false
	}
	list, _ := e.store.ListPrinters()
	for _, p := range list {
		if p.ServerID == serverID {
			return p, true
		}
	}
	return store.LocalPrinter{}, false
}

func (e *Engine) printerByImportedKeyLocked(key string) (store.LocalPrinter, bool, error) {
	p, ok, err := e.store.GetPrinter(key)
	if err != nil || ok {
		return p, ok, err
	}
	return p, false, nil
}

func (e *Engine) offlineAllowedLocked(lj store.LocalJob, now time.Time) (bool, string) {
	if e.connected() {
		return false, ""
	}
	if e.leaseActive() {
		return false, "Связь с сервером потеряна. Локальные изменения станут доступны после истечения connection lease (до 45 с)."
	}
	if lj.LocalDeleted || isTerminal(lj.Status) || lj.Status == contracts.JobPrinting {
		return false, "Задание уже завершено или обрабатывается."
	}
	if !now.Before(lj.ExpiresAt) {
		return false, "Срок хранения задания истёк."
	}
	if !lj.Downloaded || lj.PDFPath == "" || !fileExists(lj.PDFPath) {
		return false, "Документ не сохранён локально."
	}
	return true, ""
}

func (e *Engine) buildJobViewLocked(lj store.LocalJob) JobView {
	now := e.effectiveNow()
	connected := e.connected()
	leaseActive := e.leaseActive()
	v := JobView{
		Local: lj, Connected: connected, LeaseActive: leaseActive,
	}
	attempts, _ := e.store.ListAttemptsByJob(lj.Job.ID)
	if attempts == nil {
		attempts = []store.LocalAttempt{}
	}
	v.Attempts = attempts
	if len(attempts) > 0 {
		a := attempts[len(attempts)-1]
		v.LastAttempt = &a
	}
	if lj.PrinterID != nil {
		if p, ok := e.findLocalPrinterByServerIDAnyLocked(*lj.PrinterID); ok {
			v.Printer = &p
		}
	}
	v.Expired = !lj.ExpiresAt.IsZero() && !now.Before(lj.ExpiresAt)
	terminal := isTerminal(lj.Status)
	fileOK := lj.Downloaded && lj.PDFPath != "" && fileExists(lj.PDFPath)
	hasActive := false
	for _, a := range attempts {
		if a.Status == contracts.AttemptStarting || a.Status == contracts.AttemptSubmitted || a.Status == contracts.AttemptProcessing {
			hasActive = true
			break
		}
	}
	if lj.ActiveAttempt != "" && !hasActive {
		hasActive = true
	}
	offlineOK, _ := e.offlineAllowedLocked(lj, now)
	v.OfflineAllowed = offlineOK

	// ---- edit / open editor policy ----
	switch {
	case lj.SyncConflict:
		v.EditBlockReason = "Обнаружен конфликт ревизий. Требуется сверка настроек."
	case terminal:
		v.EditBlockReason = "Задание уже завершено."
	case lj.Status == contracts.JobPrinting || hasActive:
		v.EditBlockReason = "Задание печатается: настройки заблокированы."
	case v.Expired:
		v.EditBlockReason = "Срок хранения задания истёк."
	case lj.Status != contracts.JobReceived && lj.Status != contracts.JobFailed:
		v.EditBlockReason = "Задание ещё не получено ПК."
	case !fileOK:
		v.EditBlockReason = "Файл задания не сохранён локально."
	case lj.SettingsOwner == contracts.OwnerPC:
		v.CanEdit = true
	default: // telegram-owned
		v.NeedsClaim = true
		switch {
		case connected:
			v.CanEdit = true // opening editor performs atomic claim on server
		case leaseActive:
			v.EditBlockReason = "ПК не на связи. Дождитесь истечения connection lease перед офлайн-редактированием."
		case offlineOK:
			v.CanEdit = true // offline claim with base_revision
		default:
			v.EditBlockReason = "Нет связи с сервером и локальное редактирование недоступно."
		}
	}

	// ---- print policy ----
	switch {
	case lj.SyncConflict:
		v.PrintBlockReason = "Обнаружен конфликт ревизий. Сначала выполните сверку настроек."
	case terminal:
		v.PrintBlockReason = "Задание уже завершено."
	case lj.Status == contracts.JobPrinting || hasActive:
		v.PrintBlockReason = "Попытка печати уже выполняется."
	case v.Expired:
		v.PrintBlockReason = "Срок хранения задания истёк."
	case lj.Status != contracts.JobReceived && lj.Status != contracts.JobFailed:
		v.PrintBlockReason = "Задание ещё не получено ПК."
	case !fileOK:
		v.PrintBlockReason = "Файл документа отсутствует на ПК."
	case (lj.Status == contracts.JobQueued || lj.Status == contracts.JobAwaitingConfiguration):
		v.PrintBlockReason = "Задание не готово к печати."
	default:
		if v.Printer == nil {
			if lj.PrinterID == nil || *lj.PrinterID == "" {
				v.PrintBlockReason = "Принтер не выбран."
			} else {
				v.PrintBlockReason = "Выбранный принтер не найден среди локальных очередей."
			}
		} else if !v.Printer.Installed {
			v.PrintBlockReason = "Принтер недоступен: очередь не найдена в системе."
		} else if v.Printer.LastError != "" || !v.Printer.Capabilities.Usable() {
			v.PrintBlockReason = "Принтер недоступен: возможности драйвера не прочитаны. Обновите список принтеров или выберите другую очередь."
		} else if !printerPrintable(*v.Printer) {
			v.PrintBlockReason = "Принтер недоступен: " + printerStatusText(*v.Printer) + "."
		} else if !connected && !offlineOK {
			if _, reason := e.offlineAllowedLocked(lj, now); reason != "" {
				v.PrintBlockReason = reason
			} else {
				v.PrintBlockReason = "Печать недоступна в текущем состоянии связи."
			}
		} else {
			validated, verr := contracts.ValidateSettings(v.Printer.Capabilities, lj.Job.Settings, lj.Job.PageCount)
			if verr != nil {
				v.PrintBlockReason = "Исправьте настройки печати: " + verr.Error()
			} else {
				_ = validated
				v.CanPrint = true
			}
		}
	}

	// ---- preview policy ----
	if fileOK && !isTerminal(lj.Status) && lj.Status != contracts.JobExpired {
		v.CanPreview = true
	} else {
		v.PreviewBlockReason = "Файл задания недоступен."
	}

	// ---- delete policy ----
	switch {
	case terminal || lj.LocalDeleted:
		v.DeleteBlockReason = "Задание уже завершено."
	case lj.Status == contracts.JobPrinting || hasActive:
		v.DeleteBlockReason = "Нельзя удалить задание во время печати."
	case lj.Status != contracts.JobReceived && lj.Status != contracts.JobFailed && lj.Status != contracts.JobQueued:
		v.DeleteBlockReason = "Удаление недоступно в текущем статусе."
	case !connected && !offlineOK:
		if _, reason := e.offlineAllowedLocked(lj, now); reason != "" {
			v.DeleteBlockReason = reason
		} else {
			v.DeleteBlockReason = "Удаление недоступно без связи."
		}
	default:
		// Deletion before print is allowed for locally stored/received jobs.
		if lj.Status == contracts.JobQueued && !lj.Downloaded {
			v.DeleteBlockReason = "Документ ещё не получен на ПК."
		} else {
			v.CanDelete = true
		}
	}
	return v
}

func (e *Engine) jobViewLocked(jobID string) (JobView, error) {
	lj, ok, err := e.store.GetJob(jobID)
	if err != nil {
		return JobView{}, err
	}
	if !ok {
		return JobView{}, apperr.New(apperr.CodeNotFound, "Задание не найдено в локальной очереди.")
	}
	return e.buildJobViewLocked(lj), nil
}

// ListQueue returns active jobs oldest first (operator queue order).
func (e *Engine) ListQueue() ([]JobView, error) {
	e.opMu.Lock()
	defer e.opMu.Unlock()
	jobs, err := e.store.ListJobs()
	if err != nil {
		return nil, err
	}
	out := make([]JobView, 0, len(jobs))
	for _, lj := range jobs {
		switch lj.Status {
		case contracts.JobCompleted, contracts.JobCancelled, contracts.JobExpired, contracts.JobDeletedOnPC:
			continue
		}
		if lj.LocalDeleted && isTerminal(lj.Status) {
			continue
		}
		out = append(out, e.buildJobViewLocked(lj))
	}
	sort.SliceStable(out, func(i, j int) bool {
		ci, cj := out[i].Local.Job.CreatedAt, out[j].Local.Job.CreatedAt
		if !ci.Equal(cj) {
			return ci.Before(cj)
		}
		return out[i].Local.Job.ID < out[j].Local.Job.ID
	})
	return out, nil
}

// ListHistory returns recent locally known terminal jobs, newest first.
func (e *Engine) ListHistory(limit int) ([]JobView, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	e.opMu.Lock()
	defer e.opMu.Unlock()
	jobs, err := e.store.ListJobs()
	if err != nil {
		return nil, err
	}
	var out []JobView
	for _, lj := range jobs {
		if !isTerminal(lj.Status) && !lj.LocalDeleted {
			continue
		}
		out = append(out, e.buildJobViewLocked(lj))
	}
	sort.SliceStable(out, func(i, j int) bool {
		ui, uj := out[i].Local.UpdatedAt, out[j].Local.UpdatedAt
		if !ui.Equal(uj) {
			return ui.After(uj)
		}
		ci, cj := out[i].Local.Job.CreatedAt, out[j].Local.Job.CreatedAt
		if !ci.Equal(cj) {
			return ci.After(cj)
		}
		return out[i].Local.Job.ID > out[j].Local.Job.ID
	})
	if len(out) > limit {
		out = out[:limit]
	}
	if out == nil {
		out = []JobView{}
	}
	return out, nil
}

func (e *Engine) GetJobView(jobID string) (JobView, error) {
	e.opMu.Lock()
	defer e.opMu.Unlock()
	return e.jobViewLocked(jobID)
}

func (e *Engine) ListPrinterViews() ([]PrinterInfoView, error) {
	list, err := e.ListPrinters()
	if err != nil {
		return nil, err
	}
	out := make([]PrinterInfoView, 0, len(list))
	for _, p := range list {
		out = append(out, PrinterInfoView{LocalPrinter: p, Available: printerPrintable(p), StatusText: printerStatusText(p)})
	}
	return out, nil
}

// OpenJob is invoked when the operator opens the editor. For telegram-owned
// jobs it atomically claims ownership (online immediately, or offline after
// lease expiry with base_revision). Opening a PC-owned job is local-only.
func (e *Engine) OpenJob(ctx context.Context, jobID string) (JobView, error) {
	e.userMu.Lock()
	defer e.userMu.Unlock()

	e.opMu.Lock()
	lj, ok, err := e.store.GetJob(jobID)
	if err != nil {
		e.opMu.Unlock()
		return JobView{}, err
	}
	if !ok {
		e.opMu.Unlock()
		return JobView{}, apperr.New(apperr.CodeNotFound, "Задание не найдено в локальной очереди.")
	}
	view := e.buildJobViewLocked(lj)
	if !view.CanEdit {
		reason := view.EditBlockReason
		e.opMu.Unlock()
		return view, apperr.WithDetails(apperr.CodeValidation, reason, map[string]any{"reason": reason})
	}
	if lj.SettingsOwner == contracts.OwnerPC {
		e.opMu.Unlock()
		return view, nil
	}
	if e.connected() {
		client := e.currentClientLocked()
		rev := lj.Revision
		e.opMu.Unlock()
		if client == nil {
			return e.claimOffline(jobID)
		}
		cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		job, cerr := client.Claim(cctx, jobID, map[string]any{
			"expected_revision": rev, "idempotency_key": uuid.NewString(),
		})
		cancel()
		if cerr == nil {
			e.opMu.Lock()
			e.applyServerJobLocked(job, false)
			v, verr := e.jobViewLocked(jobID)
			e.opMu.Unlock()
			return v, verr
		}
		e.setNetworkFailure(cerr)
		if isNetworkLike(cerr) && !e.leaseActive() {
			return e.claimOffline(jobID)
		}
		e.opMu.Lock()
		var ae *serverclient.APIError
		if errors.As(cerr, &ae) {
			if jobView, has := jobFromAPIError(ae); has {
				e.applyServerJobLocked(jobView, false)
			}
		}
		e.opMu.Unlock()
		return JobView{}, mapServerError(cerr)
	}
	e.opMu.Unlock()
	return e.claimOffline(jobID)
}

func (e *Engine) currentClientLocked() *serverclient.Client {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.client
}

func jobFromAPIError(ae *serverclient.APIError) (contracts.Job, bool) {
	if ae.Details == nil {
		return contracts.Job{}, false
	}
	raw, ok := ae.Details["job"]
	if !ok {
		return contracts.Job{}, false
	}
	b, err := json.Marshal(raw)
	if err != nil {
		return contracts.Job{}, false
	}
	var j contracts.Job
	if json.Unmarshal(b, &j) != nil || j.ID == "" {
		return contracts.Job{}, false
	}
	return j, true
}

func isNetworkLike(err error) bool {
	var ae *serverclient.APIError
	return !errors.As(err, &ae)
}

// claimOffline enqueues an offline claim with base_revision and applies the
// local optimistic ownership transition. Must be called with userMu held.
func (e *Engine) claimOffline(jobID string) (JobView, error) {
	e.opMu.Lock()
	defer e.opMu.Unlock()
	lj, ok, err := e.store.GetJob(jobID)
	if err != nil {
		return JobView{}, err
	}
	if !ok {
		return JobView{}, apperr.New(apperr.CodeNotFound, "Задание не найдено в локальной очереди.")
	}
	if lj.SettingsOwner == contracts.OwnerPC {
		return e.buildJobViewLocked(lj), nil
	}
	now := e.effectiveNow()
	allowed, reason := e.offlineAllowedLocked(lj, now)
	if !allowed {
		errCode := apperr.CodeOfflineForbidden
		if strings.Contains(reason, "lease") {
			errCode = apperr.CodeLeaseActive
		}
		return e.buildJobViewLocked(lj), apperr.WithDetails(errCode, reason, nil)
	}
	oldRev := lj.Revision
	localSettings := cloneSettings(lj.Job.Settings)
	payload := map[string]any{
		"local_settings": localSettings,
		"printer_id":     ptrString(lj.PrinterID),
	}
	if lj.PrinterID != nil {
		if p, ok := e.findLocalPrinterByServerIDLocked(*lj.PrinterID); ok {
			payload["local_printer_id"] = p.ServerID
		}
	}
	ev := store.OutboxEvent{
		EventID: uuid.NewString(), IdempotencyKey: uuid.NewString(), JobID: jobID,
		EventType: contracts.LocalEventClaim, OccurredAt: time.Now().UTC(),
		Revision: oldRev, BaseRevision: oldRev, Payload: payload, CreatedAt: time.Now().UTC(),
	}
	if err := e.store.EnqueueEvent(ev); err != nil {
		return JobView{}, err
	}
	lj.SettingsOwner = contracts.OwnerPC
	lj.Job.SettingsOwner = contracts.OwnerPC
	lj.Revision = oldRev + 1
	lj.Job.Revision = lj.Revision
	claimedAt := time.Now().UTC()
	lj.Job.PCClaimedAt = &claimedAt
	lj.Dirty = true
	lj.Job.Settings = localSettings
	lj.LocalSettings = &localSettings
	if err := e.store.SaveJob(lj); err != nil {
		return JobView{}, err
	}
	_ = e.store.AppendLog("claimed_offline", jobID)
	e.wake()
	return e.buildJobViewLocked(lj), nil
}

func ptrString(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

type SaveSettingsInput struct {
	JobID            string                  `json:"job_id"`
	ExpectedRevision int64                   `json:"expected_revision"`
	PrinterKey       string                  `json:"printer_key"`
	CapabilitiesHash string                  `json:"capabilities_hash,omitempty"`
	Settings         contracts.PrintSettings `json:"settings"`
}

// SaveJobSettings validates settings against the target local printer's
// capability snapshot and saves them revision-safely (online) or via durable
// outbox (offline after lease expiry).
func (e *Engine) SaveJobSettings(ctx context.Context, in SaveSettingsInput) (JobView, error) {
	e.userMu.Lock()
	defer e.userMu.Unlock()
	return e.saveJobSettings(ctx, in)
}

func (e *Engine) saveJobSettings(ctx context.Context, in SaveSettingsInput) (JobView, error) {
	e.opMu.Lock()
	lj, ok, err := e.store.GetJob(in.JobID)
	if err != nil {
		e.opMu.Unlock()
		return JobView{}, err
	}
	if !ok {
		e.opMu.Unlock()
		return JobView{}, apperr.New(apperr.CodeNotFound, "Задание не найдено в локальной очереди.")
	}
	now := e.effectiveNow()
	if lj.SyncConflict {
		e.opMu.Unlock()
		return JobView{}, apperr.New(apperr.CodeConflict, "Обнаружен конфликт ревизий. Требуется сверка настроек на ПК.")
	}
	if isTerminal(lj.Status) || lj.Status == contracts.JobPrinting {
		e.opMu.Unlock()
		return JobView{}, apperr.New(apperr.CodeJobTerminal, "Задание нельзя редактировать в текущем статусе.")
	}
	if !now.Before(lj.ExpiresAt) {
		e.opMu.Unlock()
		return JobView{}, apperr.New(apperr.CodeJobExpired, "Срок хранения задания истёк.")
	}
	if lj.SettingsOwner != contracts.OwnerPC {
		e.opMu.Unlock()
		return JobView{}, apperr.New("CONTROL_ALREADY_TRANSFERRED", "Сначала откройте задание на ПК: настройки ещё принадлежат Telegram.")
	}
	if lj.Status != contracts.JobReceived && lj.Status != contracts.JobFailed {
		e.opMu.Unlock()
		return JobView{}, apperr.New("JOB_TERMINAL", "Настройки недоступны в текущем статусе задания.")
	}
	if in.ExpectedRevision > 0 && in.ExpectedRevision != lj.Revision {
		view := e.buildJobViewLocked(lj)
		e.opMu.Unlock()
		return JobView{}, apperr.WithDetails(apperr.CodeRevisionConflict, "Задание было изменено. Обновите данные.", map[string]any{
			"current_revision": lj.Revision, "job": view,
		})
	}
	printerKey := strings.TrimSpace(in.PrinterKey)
	if printerKey == "" {
		if lj.PrinterID != nil {
			if p, ok := e.findLocalPrinterByServerIDLocked(*lj.PrinterID); ok {
				printerKey = p.OSPrinterKey
			}
		}
	}
	var p store.LocalPrinter
	if printerKey != "" {
		p, ok, err = e.store.GetPrinter(printerKey)
		if err != nil {
			e.opMu.Unlock()
			return JobView{}, err
		}
		if !ok {
			e.opMu.Unlock()
			return JobView{}, apperr.New(apperr.CodePrinterUnavailable, "Принтер не найден среди локальных очередей этого ПК.")
		}
	} else if lj.PrinterID != nil {
		p, ok = e.findLocalPrinterByServerIDLocked(*lj.PrinterID)
		if !ok {
			e.opMu.Unlock()
			return JobView{}, apperr.New(apperr.CodePrinterUnavailable, "Принтер задания не найден среди локальных очередей.")
		}
		printerKey = p.OSPrinterKey
	} else {
		e.opMu.Unlock()
		return JobView{}, apperr.Validation("выберите принтер")
	}
	if !p.Installed {
		e.opMu.Unlock()
		return JobView{}, apperr.New(apperr.CodePrinterUnavailable, "Выбранный принтер недоступен: очередь не найдена в системе.")
	}
	if p.LastError != "" || !p.Capabilities.Usable() {
		e.opMu.Unlock()
		return JobView{}, apperr.New(apperr.CodePrinterUnavailable, "Возможности драйвера выбранного принтера недоступны. Обновите список принтеров или выберите другой принтер.")
	}
	currentServer := ptrString(lj.PrinterID)
	if currentServer != "" && p.ServerID != currentServer && !p.Published {
		e.opMu.Unlock()
		return JobView{}, apperr.New(apperr.CodePrinterUnavailable, "Сменить принтер можно только на опубликованный принтер этого ПК.")
	}
	if p.ServerID == "" {
		e.opMu.Unlock()
		return JobView{}, apperr.New(apperr.CodePrinterUnavailable, "Принтер ещё не синхронизирован с сервером. Повторите после обновления списка принтеров.")
	}
	if in.CapabilitiesHash != "" && in.CapabilitiesHash != p.CapabilityHash {
		view := e.buildJobViewLocked(lj)
		e.opMu.Unlock()
		return JobView{}, apperr.WithDetails(apperr.CodeCapabilitiesStale, "Возможности принтера изменились. Обновите форму настроек.", map[string]any{
			"printer_key": p.OSPrinterKey, "capabilities_hash": p.CapabilityHash, "printer": p, "job": view,
		})
	}
	validated, verr := contracts.ValidateSettings(p.Capabilities, in.Settings, lj.Job.PageCount)
	if verr != nil {
		e.opMu.Unlock()
		return JobView{}, validationError(verr)
	}
	oldRev := lj.Revision
	connected := e.connected()
	client := e.currentClientLocked()
	e.opMu.Unlock()

	if connected && client != nil {
		body := map[string]any{
			"expected_revision": oldRev, "printer_id": p.ServerID,
			"capabilities_hash": p.CapabilityHash, "settings": validated,
		}
		cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		job, serr := client.UpdateSettings(cctx, in.JobID, body)
		cancel()
		if serr == nil {
			e.opMu.Lock()
			e.applyServerJobLocked(job, false)
			v, verr := e.jobViewLocked(in.JobID)
			e.opMu.Unlock()
			return v, verr
		}
		e.setNetworkFailure(serr)
		if !isNetworkLike(serr) {
			var ae *serverclient.APIError
			if errors.As(serr, &ae) {
				if ae.Code == "CAPABILITIES_STALE" {
					e.triggerPrinterRefresh()
				}
				if j, ok := jobFromAPIError(ae); ok {
					e.opMu.Lock()
					e.applyServerJobLocked(j, false)
					e.opMu.Unlock()
				}
			}
			return JobView{}, mapServerError(serr)
		}
		// Network failure: offline path only after lease expiry.
	}

	return e.queueOfflineSettings(in.JobID, p, validated, oldRev)
}

func validationError(verr error) error {
	var ve *contracts.ValidationError
	if errors.As(verr, &ve) {
		msg := "Настройки не прошли проверку принтера"
		if len(ve.Errors) > 0 {
			msg = "Настройки не прошли проверку: " + ve.Errors[0].Message
		}
		return apperr.WithDetails(apperr.CodeValidation, msg, map[string]any{"errors": ve.Errors})
	}
	return apperr.Validation("%v", verr)
}

func (e *Engine) queueOfflineSettings(jobID string, p store.LocalPrinter, validated contracts.PrintSettings, oldRev int64) (JobView, error) {
	e.opMu.Lock()
	defer e.opMu.Unlock()
	lj, ok, err := e.store.GetJob(jobID)
	if err != nil {
		return JobView{}, err
	}
	if !ok {
		return JobView{}, apperr.New(apperr.CodeNotFound, "Задание не найдено в локальной очереди.")
	}
	now := e.effectiveNow()
	allowed, reason := e.offlineAllowedLocked(lj, now)
	if !allowed {
		code := apperr.CodeOfflineForbidden
		if strings.Contains(reason, "lease") {
			code = apperr.CodeLeaseActive
		}
		return JobView{}, apperr.WithDetails(code, reason, nil)
	}
	// Re-check local revision: another sync may have updated the job while the
	// network request was in flight.
	if lj.Revision != oldRev {
		view := e.buildJobViewLocked(lj)
		return JobView{}, apperr.WithDetails(apperr.CodeRevisionConflict, "Задание было изменено. Обновите данные.", map[string]any{
			"current_revision": lj.Revision, "job": view,
		})
	}
	if lj.SettingsOwner != contracts.OwnerPC {
		return JobView{}, apperr.New("CONTROL_ALREADY_TRANSFERRED", "Сначала откройте задание на ПК: настройки ещё принадлежат Telegram.")
	}
	payload := map[string]any{
		"printer_id": p.ServerID, "capabilities_hash": p.CapabilityHash, "settings": validated,
		"local_printer_id": p.ServerID,
	}
	ev := store.OutboxEvent{
		EventID: uuid.NewString(), IdempotencyKey: uuid.NewString(), JobID: jobID,
		EventType: contracts.LocalEventSettingsChanged, OccurredAt: time.Now().UTC(),
		Revision: oldRev, BaseRevision: oldRev, Payload: payload, CreatedAt: time.Now().UTC(),
	}
	if err := e.store.EnqueueEvent(ev); err != nil {
		return JobView{}, err
	}
	pid := p.ServerID
	lj.Job.Settings = validated
	lj.Job.PrinterID = &pid
	lj.Job.CapabilitiesHash = p.CapabilityHash
	lj.PrinterID = &pid
	lj.Revision = oldRev + 1
	lj.Job.Revision = lj.Revision
	lj.Job.SettingsOwner = contracts.OwnerPC
	lj.LocalSettings = &validated
	lj.Dirty = true
	if err := e.store.SaveJob(lj); err != nil {
		return JobView{}, err
	}
	e.wake()
	return e.buildJobViewLocked(lj), nil
}

type DeleteInput struct {
	JobID string `json:"job_id"`
}

// DeleteJob deletes a job before printing. If the PC is offline after lease
// expiry the deletion is applied locally and queued in the durable outbox.
func (e *Engine) DeleteJob(ctx context.Context, in DeleteInput) (JobView, error) {
	e.userMu.Lock()
	defer e.userMu.Unlock()
	e.opMu.Lock()
	lj, ok, err := e.store.GetJob(in.JobID)
	if err != nil {
		e.opMu.Unlock()
		return JobView{}, err
	}
	if !ok {
		e.opMu.Unlock()
		return JobView{}, apperr.New(apperr.CodeNotFound, "Задание не найдено в локальной очереди.")
	}
	view := e.buildJobViewLocked(lj)
	if !view.CanDelete {
		reason := view.DeleteBlockReason
		e.opMu.Unlock()
		return JobView{}, apperr.WithDetails(apperr.CodeValidation, reason, nil)
	}
	oldRev := lj.Revision
	connected := e.connected()
	client := e.currentClientLocked()
	e.opMu.Unlock()

	if connected && client != nil {
		cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		job, derr := client.DeleteJob(cctx, in.JobID)
		cancel()
		if derr == nil {
			e.opMu.Lock()
			if lj2, ok, _ := e.store.GetJob(in.JobID); ok {
				removeFile(lj2.PDFPath)
				lj2.PDFPath = ""
				lj2.Downloaded = false
				_ = e.store.SaveJob(lj2)
			}
			e.applyServerJobLocked(job, false)
			if lj2, ok, _ := e.store.GetJob(in.JobID); ok && lj2.PDFPath != "" {
				removeFile(lj2.PDFPath)
				lj2.PDFPath = ""
				lj2.Downloaded = false
				_ = e.store.SaveJob(lj2)
			}
			v, verr := e.jobViewLocked(in.JobID)
			e.opMu.Unlock()
			return v, verr
		}
		e.setNetworkFailure(derr)
		if !isNetworkLike(derr) {
			var ae *serverclient.APIError
			if errors.As(derr, &ae) {
				if j, ok := jobFromAPIError(ae); ok {
					e.opMu.Lock()
					e.applyServerJobLocked(j, false)
					e.opMu.Unlock()
				}
			}
			return JobView{}, mapServerError(derr)
		}
	}
	return e.deleteOffline(in.JobID, oldRev)
}

func (e *Engine) deleteOffline(jobID string, oldRev int64) (JobView, error) {
	e.opMu.Lock()
	defer e.opMu.Unlock()
	lj, ok, err := e.store.GetJob(jobID)
	if err != nil {
		return JobView{}, err
	}
	if !ok {
		return JobView{}, apperr.New(apperr.CodeNotFound, "Задание не найдено в локальной очереди.")
	}
	now := e.effectiveNow()
	allowed, reason := e.offlineAllowedLocked(lj, now)
	if !allowed {
		code := apperr.CodeOfflineForbidden
		if strings.Contains(reason, "lease") {
			code = apperr.CodeLeaseActive
		}
		return JobView{}, apperr.WithDetails(code, reason, nil)
	}
	if lj.Revision != oldRev {
		return JobView{}, apperr.New(apperr.CodeRevisionConflict, "Задание было изменено. Обновите данные.")
	}
	// If receipt was not acknowledged yet, ensure it is queued before delete.
	if !lj.ReceivedAcked {
		has, _ := e.store.HasPendingEventForJob(jobID, contracts.LocalEventReceived)
		if !has {
			base := oldRev - 1
			if base < 0 {
				base = 0
			}
			ev := store.OutboxEvent{
				EventID: uuid.NewString(), IdempotencyKey: uuid.NewString(), JobID: jobID,
				EventType: contracts.LocalEventReceived, OccurredAt: time.Now().UTC(),
				Revision: base, BaseRevision: base,
				Payload:   map[string]any{"pdf_sha256": lj.PDFSHA256, "local_storage_confirmed": true},
				CreatedAt: time.Now().UTC(),
			}
			_ = e.store.EnqueueEvent(ev)
		}
	}
	ev := store.OutboxEvent{
		EventID: uuid.NewString(), IdempotencyKey: uuid.NewString(), JobID: jobID,
		EventType: contracts.LocalEventDelete, OccurredAt: time.Now().UTC(),
		Revision: oldRev, BaseRevision: oldRev, CreatedAt: time.Now().UTC(),
	}
	if err := e.store.EnqueueEvent(ev); err != nil {
		return JobView{}, err
	}
	if lj.PDFPath != "" {
		removeFile(lj.PDFPath)
	}
	lj.PDFPath = ""
	lj.Downloaded = false
	lj.LocalDeleted = true
	lj.Status = contracts.JobDeletedOnPC
	lj.Job.Status = contracts.JobDeletedOnPC
	lj.Revision = oldRev + 1
	lj.Job.Revision = lj.Revision
	lj.ActiveAttempt = ""
	lj.LastError = ""
	if err := e.store.SaveJob(lj); err != nil {
		return JobView{}, err
	}
	_ = e.store.AppendLog("deleted_offline", jobID)
	e.wake()
	return e.buildJobViewLocked(lj), nil
}

type PrintInput struct {
	JobID string `json:"job_id"`
}

// StartPrint creates an immutable print attempt snapshot and only then submits
// the normalized PDF to the OS spooler. It is the ONLY path that prints, and
// it is triggered only by the explicit GUI Напечатать action. It never retries
// automatically.
func (e *Engine) StartPrint(ctx context.Context, in PrintInput) (JobView, error) {
	e.userMu.Lock()
	defer e.userMu.Unlock()
	e.opMu.Lock()
	lj, ok, err := e.store.GetJob(in.JobID)
	if err != nil {
		e.opMu.Unlock()
		return JobView{}, err
	}
	if !ok {
		e.opMu.Unlock()
		return JobView{}, apperr.New(apperr.CodeNotFound, "Задание не найдено в локальной очереди.")
	}
	view := e.buildJobViewLocked(lj)
	if !view.CanPrint {
		reason := view.PrintBlockReason
		e.opMu.Unlock()
		return JobView{}, apperr.WithDetails(apperr.CodePrinterUnavailable, reason, nil)
	}
	p := *view.Printer
	validated, verr := contracts.ValidateSettings(p.Capabilities, lj.Job.Settings, lj.Job.PageCount)
	if verr != nil {
		e.opMu.Unlock()
		return JobView{}, validationError(verr)
	}
	pdfPath, pageCount := lj.PDFPath, lj.Job.PageCount
	oldOwner := lj.SettingsOwner
	attempts, _ := e.store.ListAttemptsByJob(in.JobID)
	nextNo := 1
	for _, a := range attempts {
		if a.AttemptNo >= nextNo {
			nextNo = a.AttemptNo + 1
		}
	}
	idemKey := uuid.NewString()
	localID := uuid.NewString()
	connected := e.connected()
	client := e.currentClientLocked()
	now := time.Now().UTC()
	e.opMu.Unlock()

	// Verify printer availability live right before starting an attempt.
	sctx, scancel := context.WithTimeout(ctx, 8*time.Second)
	liveState, serr := e.adapter.GetPrinterStatus(sctx, p.SystemName)
	scancel()
	if serr != nil || (liveState != contracts.PrinterReady && liveState != contracts.PrinterBusy) {
		msg := "Принтер недоступен: " + printerStatusText(store.LocalPrinter{Installed: true, State: liveState})
		if serr != nil {
			msg = "Не удалось проверить состояние принтера: " + safeErr(serr)
		}
		e.opMu.Lock()
		if lj2, ok, _ := e.store.GetJob(in.JobID); ok {
			lj2.LastError = msg
			_ = e.store.SaveJob(lj2)
		}
		e.opMu.Unlock()
		return JobView{}, apperr.New(apperr.CodePrinterUnavailable, msg)
	}

	// Online: create the server attempt (revision/state/capability checks
	// happen before anything is sent to the spooler).
	if connected && client != nil {
		cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		resp, aerr := client.CreateAttempt(cctx, in.JobID, idemKey)
		cancel()
		if aerr == nil {
			att := resp.Attempt
			localAttempt := store.LocalAttempt{
				ID: localID, JobID: in.JobID, AttemptNo: att.AttemptNo, PrinterID: p.ServerID,
				PrinterSystemName: p.SystemName, SettingsSnapshot: att.SettingsSnapshot,
				Status: att.Status, StartedAt: att.StartedAt, IdempotencyKey: idemKey,
				ServerAttemptID: att.ID,
			}
			if localAttempt.SettingsSnapshot.VendorOptions == nil {
				localAttempt.SettingsSnapshot = validated
			}
			e.opMu.Lock()
			if err := e.store.SaveAttempt(localAttempt); err != nil {
				e.opMu.Unlock()
				return JobView{}, err
			}
			lj2, ok, _ := e.store.GetJob(in.JobID)
			if ok {
				lj2.ActiveAttempt = localID
				lj2.LastError = ""
				_ = e.store.SaveJob(lj2)
			}
			e.applyServerJobLocked(resp.Job, false)
			if lj3, ok, _ := e.store.GetJob(in.JobID); ok {
				lj3.ActiveAttempt = localID
				lj3.SettingsOwner = contracts.OwnerPC
				lj3.Job.SettingsOwner = contracts.OwnerPC
				_ = e.store.SaveJob(lj3)
			}
			e.opMu.Unlock()
			return e.submitAttempt(ctx, in.JobID, localID, p, pdfPath, pageCount, connected, client)
		}
		e.setNetworkFailure(aerr)
		if !isNetworkLike(aerr) {
			var ae *serverclient.APIError
			if errors.As(aerr, &ae) {
				if j, ok := jobFromAPIError(ae); ok {
					e.opMu.Lock()
					e.applyServerJobLocked(j, false)
					e.opMu.Unlock()
				}
			}
			return JobView{}, mapServerError(aerr)
		}
		// Network failure: only continue offline if lease has expired; reuse
		// the same idempotency key so reconnect deduplicates the attempt.
	}

	// Offline path: only after lease expiry for downloaded jobs. Re-check.
	e.opMu.Lock()
	lj, ok, err = e.store.GetJob(in.JobID)
	if err != nil || !ok {
		e.opMu.Unlock()
		if err != nil {
			return JobView{}, err
		}
		return JobView{}, apperr.New(apperr.CodeNotFound, "Задание не найдено в локальной очереди.")
	}
	allowed, reason := e.offlineAllowedLocked(lj, e.effectiveNow())
	if !allowed {
		e.opMu.Unlock()
		code := apperr.CodeOfflineForbidden
		if strings.Contains(reason, "lease") {
			code = apperr.CodeLeaseActive
		}
		return JobView{}, apperr.WithDetails(code, reason, nil)
	}
	olderAttempts, _ := e.store.ListAttemptsByJob(in.JobID)
	for _, a := range olderAttempts {
		if a.Status == contracts.AttemptStarting || a.Status == contracts.AttemptSubmitted || a.Status == contracts.AttemptProcessing {
			e.opMu.Unlock()
			return JobView{}, apperr.New(apperr.CodeAttemptActive, "Предыдущая попытка печати ещё выполняется.")
		}
	}
	// Use actual current job settings for the immutable snapshot.
	snapshot, verr := contracts.ValidateSettings(p.Capabilities, lj.Job.Settings, lj.Job.PageCount)
	if verr != nil {
		e.opMu.Unlock()
		return JobView{}, validationError(verr)
	}
	latestRev := lj.Revision
	localAttempt := store.LocalAttempt{
		ID: localID, JobID: in.JobID, AttemptNo: nextNo, PrinterID: p.ServerID,
		PrinterSystemName: p.SystemName, SettingsSnapshot: snapshot,
		Status: contracts.AttemptStarting, StartedAt: now, IdempotencyKey: idemKey, Offline: true,
	}
	if err := e.store.SaveAttempt(localAttempt); err != nil {
		e.opMu.Unlock()
		return JobView{}, err
	}
	startEv := store.OutboxEvent{
		EventID: uuid.NewString(), IdempotencyKey: idemKey, JobID: in.JobID,
		EventType: contracts.LocalEventAttemptStarted, LocalAttemptID: localID, OccurredAt: now,
		Revision: latestRev, BaseRevision: latestRev,
		Payload:   map[string]any{"printer_id": p.ServerID, "local_attempt_id": localID},
		CreatedAt: now,
	}
	if err := e.store.EnqueueEvent(startEv); err != nil {
		e.opMu.Unlock()
		return JobView{}, err
	}
	lj.ActiveAttempt = localID
	lj.Status = contracts.JobPrinting
	lj.Job.Status = contracts.JobPrinting
	lj.SettingsOwner = contracts.OwnerPC
	lj.Job.SettingsOwner = contracts.OwnerPC
	lj.Job.Settings = snapshot
	lj.Job.PrinterID = &p.ServerID
	lj.PrinterID = &p.ServerID
	lj.Job.CapabilitiesHash = p.CapabilityHash
	lj.Revision = latestRev + 1
	lj.Job.Revision = lj.Revision
	lj.Job.UpdatedAt = now
	lj.LastError = ""
	_ = oldOwner
	if err := e.store.SaveJob(lj); err != nil {
		e.opMu.Unlock()
		return JobView{}, err
	}
	e.opMu.Unlock()
	e.wake()
	return e.submitAttempt(ctx, in.JobID, localID, p, pdfPath, pageCount, false, nil)
}

func (e *Engine) submitAttempt(ctx context.Context, jobID, localAttemptID string, p store.LocalPrinter, pdfPath string, pageCount int, connected bool, client *serverclient.Client) (JobView, error) {
	e.opMu.Lock()
	a, ok, err := e.store.GetAttempt(localAttemptID)
	lj, jok, jerr := e.store.GetJob(jobID)
	e.opMu.Unlock()
	if err != nil || !ok || jerr != nil || !jok {
		return JobView{}, apperr.New(apperr.CodeInternal, "Не удалось прочитать локальную попытку печати.")
	}
	now := time.Now().UTC()
	subCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	osJobID, submitErr := e.adapter.Submit(subCtx, adapterSubmission(lj, a, pdfPath, pageCount))
	cancel()
	if submitErr != nil {
		msg := "Не удалось отправить задание на печать: " + safeErr(submitErr)
		e.opMu.Lock()
		a.Status = contracts.AttemptFailed
		code := "SPOOLER_SUBMIT_FAILED"
		a.ErrorCode = code
		a.ErrorMessage = msg
		a.FinishedAt = &now
		_ = e.store.SaveAttempt(a)
		lj2, jok2, _ := e.store.GetJob(jobID)
		if !jok2 || lj2.Job.ID == "" {
			lj2 = lj
		}
		oldStatus := lj2.Status
		lj2.Status = contracts.JobFailed
		lj2.Job.Status = contracts.JobFailed
		lj2.ActiveAttempt = ""
		lj2.LastError = msg
		if oldStatus == contracts.JobPrinting {
			lj2.Revision++
			lj2.Job.Revision = lj2.Revision
		}
		lj2.Job.UpdatedAt = now
		_ = e.store.SaveJob(lj2)
		rev := lj2.Revision
		ev := store.OutboxEvent{
			EventID: uuid.NewString(), IdempotencyKey: uuid.NewString(), JobID: jobID,
			EventType: contracts.LocalEventAttemptStatus, OccurredAt: now,
			Revision: rev, BaseRevision: rev, LocalAttemptID: localAttemptID,
			Payload: map[string]any{
				"status": "failed", "error_code": code, "error_message": msg, "finished_at": now,
				"raw_status": map[string]any{"stage": "submit"},
			},
			CreatedAt: now,
		}
		if a.ServerAttemptID != "" && e.connected() {
			_ = e.store.EnqueueEvent(ev) // durable first; direct flush sends immediately
		} else {
			_ = e.store.EnqueueEvent(ev)
		}
		e.opMu.Unlock()
		_ = e.store.AppendLog("attempt_failed", jobID)
		e.wake()
		// Try to deliver promptly when the attempt already exists on server.
		if client != nil && a.ServerAttemptID != "" && connected {
			e.forceFlush(ctx)
		}
		v, _ := e.GetJobView(jobID)
		return v, apperr.WithDetails(apperr.CodePrinterUnavailable, msg, nil)
	}

	e.opMu.Lock()
	a.Status = contracts.AttemptSubmitted
	a.OSJobID = osJobID
	a.SubmittedAt = &now
	a.RawStatus = map[string]any{"stage": "submitted"}
	_ = e.store.SaveAttempt(a)
	lj2, ok, _ := e.store.GetJob(jobID)
	if ok {
		lj2.Status = contracts.JobPrinting
		lj2.Job.Status = contracts.JobPrinting
		lj2.SettingsOwner = contracts.OwnerPC
		lj2.Job.SettingsOwner = contracts.OwnerPC
		lj2.ActiveAttempt = localAttemptID
		lj2.LastError = ""
		lj2.Job.Settings = a.SettingsSnapshot
		_ = e.store.SaveJob(lj2)
	}
	rev := int64(0)
	if ok {
		rev = lj2.Revision
	}
	ev := store.OutboxEvent{
		EventID: uuid.NewString(), IdempotencyKey: uuid.NewString(), JobID: jobID,
		EventType: contracts.LocalEventAttemptStatus, OccurredAt: now,
		Revision: rev, BaseRevision: rev, LocalAttemptID: localAttemptID,
		Payload: map[string]any{
			"status": "submitted", "os_job_id": osJobID, "submitted_at": now,
			"raw_status": map[string]any{"stage": "submitted"},
		},
		CreatedAt: now,
	}
	_ = e.store.EnqueueEvent(ev)
	e.opMu.Unlock()
	_ = e.store.AppendLog("attempt_submitted", jobID)
	e.wake()
	if connected && client != nil && a.ServerAttemptID != "" {
		e.forceFlush(ctx)
	}
	v, _ := e.GetJobView(jobID)
	return v, nil
}

func adapterSubmission(lj store.LocalJob, a store.LocalAttempt, pdfPath string, pageCount int) adapter.Submission {
	return adapter.Submission{
		PDFPath: pdfPath, JobID: lj.Job.ID, AttemptID: a.ID,
		PrinterSystemName: a.PrinterSystemName, Settings: a.SettingsSnapshot,
		PageCount: pageCount, Title: lj.Job.SourceFilename, IdempotencyKey: a.IdempotencyKey,
	}
}

func (e *Engine) forceFlush(ctx context.Context) {
	fctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	_ = e.flushOutbox(fctx)
	_ = ctx
}

type ResolveConflictInput struct {
	JobID    string `json:"job_id"`
	UseLocal bool   `json:"use_local"`
}

// ResolveConflict reconciles a sync_conflict on the PC: the operator explicitly
// chooses the local PC snapshot or the server snapshot. No last-write-wins.
func (e *Engine) ResolveConflict(ctx context.Context, in ResolveConflictInput) (JobView, error) {
	e.userMu.Lock()
	defer e.userMu.Unlock()
	e.opMu.Lock()
	lj, ok, err := e.store.GetJob(in.JobID)
	if err != nil {
		e.opMu.Unlock()
		return JobView{}, err
	}
	if !ok {
		e.opMu.Unlock()
		return JobView{}, apperr.New(apperr.CodeNotFound, "Задание не найдено в локальной очереди.")
	}
	if !lj.SyncConflict {
		e.opMu.Unlock()
		return JobView{}, apperr.New(apperr.CodeValidation, "У задания нет конфликта для сверки.")
	}
	connected := e.connected()
	client := e.currentClientLocked()
	e.opMu.Unlock()
	if !connected || client == nil {
		return JobView{}, apperr.New(apperr.CodePCUnavailable, "Для сверки конфликта требуется подключение к серверу.")
	}
	cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	fresh, err := client.GetJob(cctx, in.JobID)
	cancel()
	if err != nil {
		e.setNetworkFailure(err)
		return JobView{}, mapServerError(err)
	}
	// Claim with the current server revision transfers ownership (if still
	// telegram) and clears sync_conflict when ownership was still telegram.
	cctx, cancel = context.WithTimeout(ctx, 15*time.Second)
	job, err := client.Claim(cctx, in.JobID, map[string]any{
		"expected_revision": fresh.Revision, "idempotency_key": uuid.NewString(),
	})
	cancel()
	if err != nil {
		e.setNetworkFailure(err)
		return JobView{}, mapServerError(err)
	}

	if in.UseLocal {
		e.opMu.Lock()
		localJob, ok, _ := e.store.GetJob(in.JobID)
		e.opMu.Unlock()
		if !ok {
			return JobView{}, apperr.New(apperr.CodeNotFound, "Задание не найдено в локальной очереди.")
		}
		printerID := ptrString(localJob.PrinterID)
		if localJob.Conflict != nil && localJob.Conflict.LocalPrinterID != nil && *localJob.Conflict.LocalPrinterID != "" {
			printerID = *localJob.Conflict.LocalPrinterID
		}
		if localJob.Job.PrinterID != nil && *localJob.Job.PrinterID != "" {
			if printerID == "" {
				printerID = *localJob.Job.PrinterID
			}
		}
		e.opMu.Lock()
		p, pok := e.findLocalPrinterByServerIDLocked(printerID)
		if !pok {
			// fall back to any current local printer mapping
			p, pok = e.findLocalPrinterByServerIDLocked(ptrString(localJob.Job.PrinterID))
		}
		localSettings := chosenSettings(localJob)
		if localJob.Conflict != nil && localJob.Conflict.LocalSettings != nil {
			localSettings = *localJob.Conflict.LocalSettings
		}
		e.opMu.Unlock()
		if !pok {
			return JobView{}, apperr.New(apperr.CodePrinterUnavailable, "Локальный принтер из сохранённого снимка не найден на ПК. Выберите вариант сервера или восстановите принтер.")
		}
		validated, verr := contracts.ValidateSettings(p.Capabilities, localSettings, localJob.Job.PageCount)
		if verr != nil {
			return JobView{}, validationError(verr)
		}
		body := map[string]any{
			"expected_revision": job.Revision, "printer_id": p.ServerID,
			"capabilities_hash": p.CapabilityHash, "settings": validated,
		}
		cctx, cancel = context.WithTimeout(ctx, 15*time.Second)
		job, err = client.UpdateSettings(cctx, in.JobID, body)
		cancel()
		if err != nil {
			e.setNetworkFailure(err)
			return JobView{}, mapServerError(err)
		}
	} else {
		// Server snapshot wins. If the job is still marked conflicted on the
		// server (owner already PC), a settings save of the server snapshot
		// clears sync_conflict through the normal path.
		if job.SyncConflict {
			if job.PrinterID == nil || *job.PrinterID == "" {
				return JobView{}, apperr.New(apperr.CodeValidation, "На сервере не выбран принтер; выберите локальный вариант сверки.")
			}
			body := map[string]any{
				"expected_revision": job.Revision, "printer_id": *job.PrinterID,
				"capabilities_hash": job.CapabilitiesHash, "settings": job.Settings,
			}
			cctx, cancel = context.WithTimeout(ctx, 15*time.Second)
			job, err = client.UpdateSettings(cctx, in.JobID, body)
			cancel()
			if err != nil {
				e.setNetworkFailure(err)
				return JobView{}, mapServerError(err)
			}
		}
	}
	e.opMu.Lock()
	_ = e.store.ResolveJobEvents(in.JobID)
	// Preserve local file flags while adopting the reconciled server job.
	e.applyServerJobLocked(job, false)
	if lj2, ok, _ := e.store.GetJob(in.JobID); ok {
		lj2.SyncConflict = false
		lj2.Job.SyncConflict = false
		lj2.Conflict = nil
		lj2.LocalSettings = nil
		lj2.Dirty = false
		lj2.LastError = ""
		_ = e.store.SaveJob(lj2)
	}
	e.opMu.Unlock()
	_ = e.store.AppendLog("conflict_resolved", in.JobID)
	e.wake()
	v, _ := e.GetJobView(in.JobID)
	return v, nil
}

type EventsPollResult struct {
	Cursor int64    `json:"cursor"`
	Events []string `json:"events"`
}

// PollEvents returns local service notifications after cursor (used by GUI for
// auto-activation on new jobs).
func (e *Engine) PollEvents(cursor int64) (EventsPollResult, error) {
	events, err := e.store.EventsAfter(cursor)
	if err != nil {
		return EventsPollResult{}, err
	}
	last, err := e.store.LastLogID()
	if err != nil {
		return EventsPollResult{}, err
	}
	if events == nil {
		events = []string{}
	}
	if last < cursor {
		last = cursor
	}
	return EventsPollResult{Cursor: last, Events: events}, nil
}

type PreviewResult struct {
	Base64 string `json:"base64"`
	SHA256 string `json:"sha256"`
}

// GetPreview returns the locally stored normalized PDF for PDF.js preview.
func (e *Engine) GetPreview(jobID string) (PreviewResult, error) {
	e.opMu.Lock()
	lj, ok, err := e.store.GetJob(jobID)
	e.opMu.Unlock()
	if err != nil {
		return PreviewResult{}, err
	}
	if !ok {
		return PreviewResult{}, apperr.New(apperr.CodeNotFound, "Задание не найдено в локальной очереди.")
	}
	if !lj.Downloaded || lj.PDFPath == "" {
		return PreviewResult{}, apperr.New(apperr.CodeJobExpired, "Файл задания отсутствует на ПК.")
	}
	if isTerminal(lj.Status) {
		return PreviewResult{}, apperr.New(apperr.CodeJobTerminal, "Файл задания уже удалён.")
	}
	data, err := os.ReadFile(lj.PDFPath)
	if err != nil {
		return PreviewResult{}, apperr.New(apperr.CodeJobExpired, "Не удалось прочитать локальный файл задания.")
	}
	return PreviewResult{Base64: base64.StdEncoding.EncodeToString(data), SHA256: sha256Hex(data)}, nil
}

// pollLoop polls OS spooler status for active print attempts, persists every
// transition and reports it to the server (immediately online or via outbox).
func (e *Engine) pollLoop(ctx context.Context) {
	t := time.NewTicker(2 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			e.pollAttemptsOnce(ctx)
		}
	}
}

func (e *Engine) pollAttemptsOnce(ctx context.Context) {
	e.opMu.Lock()
	active, err := e.store.ListActiveAttempts()
	e.opMu.Unlock()
	if err != nil || len(active) == 0 {
		return
	}
	for _, a := range active {
		if ctx.Err() != nil {
			return
		}
		if a.OSJobID == "" {
			// Submitted not yet confirmed; nothing to poll.
			if time.Since(a.StartedAt) > 2*time.Minute {
				e.opMu.Lock()
				if cur, ok, _ := e.store.GetAttempt(a.ID); ok && cur.OSJobID == "" && cur.Status == contracts.AttemptStarting {
					now := time.Now().UTC()
					cur.Status = contracts.AttemptFailed
					cur.ErrorCode = "SPOOLER_NO_JOB_ID"
					cur.ErrorMessage = "Спулер не вернул идентификатор задания"
					cur.FinishedAt = &now
					_ = e.store.SaveAttempt(cur)
				}
				e.opMu.Unlock()
			}
			continue
		}
		sctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		st, serr := e.adapter.GetJobStatus(sctx, a.PrinterSystemName, a.OSJobID)
		cancel()
		if serr != nil {
			e.log.Warn("spooler status poll failed", "job_id", a.JobID, "attempt_id", a.ID, "error", safeErr(serr))
			continue
		}
		e.applySpoolerStatus(ctx, a.ID, st)
	}
}

func (e *Engine) applySpoolerStatus(ctx context.Context, localAttemptID string, st adapter.JobStatus) {
	e.opMu.Lock()
	a, ok, err := e.store.GetAttempt(localAttemptID)
	if err != nil || !ok {
		e.opMu.Unlock()
		return
	}
	if contracts.IsTerminalAttemptStatus(a.Status) {
		e.opMu.Unlock()
		return
	}
	now := time.Now().UTC()
	var target contracts.PrintAttemptStatus
	switch st.State {
	case adapter.JobQueued:
		if a.Status == contracts.AttemptStarting {
			target = contracts.AttemptSubmitted
		} else {
			target = a.Status
		}
	case adapter.JobProcessing:
		target = contracts.AttemptProcessing
	case adapter.JobCompleted:
		target = contracts.AttemptCompleted
	case adapter.JobFailed:
		target = contracts.AttemptFailed
	case adapter.JobCancelled:
		target = contracts.AttemptCancelled
	default: // unknown
		a.LastPolledAt = &now
		raw := a.RawStatus
		if raw == nil {
			raw = map[string]any{}
		}
		n := 0
		if f, ok := asFloat(raw["unknown_polls"]); ok {
			n = int(f)
		}
		raw["unknown_polls"] = n + 1
		raw["state"] = "unknown"
		raw["message"] = st.Message
		a.RawStatus = raw
		_ = e.store.SaveAttempt(a)
		if n >= 30 {
			if lj, ok, _ := e.store.GetJob(a.JobID); ok && lj.LastError == "" {
				lj.LastError = "Статус задания в системном спулере неизвестен; ожидание подтверждения."
				_ = e.store.SaveJob(lj)
			}
		}
		e.opMu.Unlock()
		return
	}
	if target == a.Status {
		a.LastPolledAt = &now
		if st.Raw != nil {
			a.RawStatus = st.Raw
		}
		_ = e.store.SaveAttempt(a)
		e.opMu.Unlock()
		return
	}
	// Validate transition locally (mirrors contracts state machine).
	if !contracts.CanTransitionAttempt(a.Status, target) {
		e.opMu.Unlock()
		return
	}
	terminal := contracts.IsTerminalAttemptStatus(target)
	if target == contracts.AttemptSubmitted || target == contracts.AttemptProcessing {
		if a.SubmittedAt == nil {
			a.SubmittedAt = &now
		}
	}
	if terminal && a.FinishedAt == nil {
		a.FinishedAt = &now
	}
	oldStatus := a.Status
	a.Status = target
	a.LastPolledAt = &now
	if st.Raw != nil {
		a.RawStatus = st.Raw
	}
	msg := st.Message
	if (target == contracts.AttemptFailed || target == contracts.AttemptCancelled) && msg == "" {
		msg = "Системный спулер сообщил об ошибке печати"
	}
	if target == contracts.AttemptFailed || target == contracts.AttemptCancelled {
		code := "SPOOLER_FAILED"
		if target == contracts.AttemptCancelled {
			code = "SPOOLER_CANCELLED"
		}
		a.ErrorCode = code
		a.ErrorMessage = msg
	}
	_ = e.store.SaveAttempt(a)

	lj, jok, _ := e.store.GetJob(a.JobID)
	var patchStatus string
	switch target {
	case contracts.AttemptSubmitted:
		patchStatus = "submitted"
	case contracts.AttemptProcessing:
		patchStatus = "processing"
	case contracts.AttemptCompleted:
		patchStatus = "completed"
	case contracts.AttemptFailed:
		patchStatus = "failed"
	case contracts.AttemptCancelled:
		patchStatus = "cancelled"
	}
	patch := map[string]any{"status": patchStatus}
	if a.OSJobID != "" {
		patch["os_job_id"] = a.OSJobID
	}
	if a.SubmittedAt != nil {
		patch["submitted_at"] = *a.SubmittedAt
	}
	if terminal && a.FinishedAt != nil {
		patch["finished_at"] = *a.FinishedAt
	}
	if a.ErrorCode != "" {
		patch["error_code"] = a.ErrorCode
	}
	if a.ErrorMessage != "" {
		patch["error_message"] = a.ErrorMessage
	}
	if st.Raw != nil {
		patch["raw_status"] = st.Raw
	} else if a.RawStatus != nil {
		patch["raw_status"] = a.RawStatus
	}
	// Local job state transition + optimistic revision bump for terminal
	// transitions (server PatchAttempt increments job revision once).
	if jok {
		lj.Job.UpdatedAt = now
		if target == contracts.AttemptCompleted {
			lj.Status = contracts.JobCompleted
			lj.Job.Status = contracts.JobCompleted
			lj.ActiveAttempt = ""
			lj.LastError = ""
			completedAt := now
			lj.Job.CompletedAt = &completedAt
			if lj.Revision > 0 {
				lj.Revision++
			}
			lj.Job.Revision = lj.Revision
			if lj.PDFPath != "" {
				removeFile(lj.PDFPath)
			}
			lj.PDFPath = ""
			lj.Downloaded = false
			lj.Job.CompletedAt = &completedAt
		} else if target == contracts.AttemptFailed || target == contracts.AttemptCancelled {
			lj.Status = contracts.JobFailed
			lj.Job.Status = contracts.JobFailed
			lj.ActiveAttempt = ""
			lj.LastError = msg
			if lj.Revision > 0 {
				lj.Revision++
			}
			lj.Job.Revision = lj.Revision
		} else if oldStatus == contracts.AttemptStarting {
			lj.Status = contracts.JobPrinting
			lj.Job.Status = contracts.JobPrinting
		}
		_ = e.store.SaveJob(lj)
	}
	rev := int64(0)
	if jok {
		rev = lj.Revision
	}
	ev := store.OutboxEvent{
		EventID: uuid.NewString(), IdempotencyKey: uuid.NewString(), JobID: a.JobID,
		EventType: contracts.LocalEventAttemptStatus, OccurredAt: now,
		Revision: rev, BaseRevision: rev, LocalAttemptID: a.ID,
		Payload: patch, CreatedAt: now,
	}
	_ = e.store.EnqueueEvent(ev)
	serverAttemptID := a.ServerAttemptID
	e.opMu.Unlock()

	if terminal {
		kind := "attempt_completed"
		if target == contracts.AttemptFailed || target == contracts.AttemptCancelled {
			kind = "attempt_failed"
		}
		_ = e.store.AppendLog(kind, a.JobID)
	}
	e.wake()
	// Prompt delivery online when the server already knows this attempt.
	if serverAttemptID != "" && e.connected() {
		e.forceFlush(ctx)
	}
}
